#!/usr/bin/env python3
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
"""Real platform and Grafana acceptance test. Run only in an isolated CI VM.

Run as root at the repository root with the built Agent, apiserver and profiler
in _output/bin, BPF objects in _output/bpf, Docker, local Chrome, Playwright and
protobuf. Requires an isolated Elasticsearch on 127.0.0.1:19200 and free ports
12740, 19704 and 13000. Optionally set HUATUO_BROWSER_EVIDENCE for screenshots.
"""

import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import uuid
from contextlib import contextmanager
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode, urlparse
from urllib.request import Request, urlopen

from google.protobuf import descriptor_pb2, descriptor_pool, message_factory
from playwright.sync_api import sync_playwright

# Summary links filter by the host name recorded by the Agent.
NODE = os.uname().nodename
API = 'http://127.0.0.1:12740/v1/profiling'
ES = 'http://127.0.0.1:19200/'
MAIN = 'profiles-' + str(uuid.uuid4())
RECORDINGS = 'recordings-' + str(uuid.uuid4())
GRAFANA = 'http://127.0.0.1:13000'
BOARDS = Path('build/docker/grafana')
BINS = Path('_output/bin').resolve()
RPC = '/recordings/querier.v1.QuerierService/'
PROFILE = 'process_cpu:cpu:nanoseconds:cpu:nanoseconds'


def http(url, method='GET', body=None, token=None, status=200):
    headers = {}
    if token:
        headers['Authorization'] = 'Bearer ' + token
    if isinstance(body, bytes):
        headers['Content-Type'] = 'application/proto'
    elif body is not None:
        headers['Content-Type'] = 'application/json'
        body = json.dumps(body).encode()
    try:
        result = urlopen(Request(url, body, headers, method=method), timeout=35)
    except HTTPError as error:
        result = error
    with result:
        raw = result.read()
        assert result.status == status, (method, url, result.status, status, raw[:500])
        if 'json' in result.headers.get('Content-Type', ''):
            return json.loads(raw)
        return raw


def api(path, *args, token='owner', **kwargs):
    return http(API + path, *args, token=token, **kwargs)


def wait_ready(url, token=None, status=200):
    for _ in range(80):
        try:
            http(url, token=token, status=status)
            return
        except (OSError, AssertionError):
            time.sleep(.25)
    http(url, token=token, status=status)


@contextmanager
def process(*args, cwd=None):
    child = subprocess.Popen(args, cwd=cwd, stdout=subprocess.DEVNULL if args[0] == 'yes' else None)
    try:
        yield child
    finally:
        child.terminate()
        child.wait(timeout=30)


def configure(work):
    storage = f'''Address = "{ES.rstrip("/")}"
Username = "integration"
Password = "integration"
Index = "{MAIN}"
FineGrainedRecordingIndex = "{RECORDINGS}"
'''
    (work / 'huatuo-bamai.conf').write_text(f'''EnabledModules = ["tracing_status"]
[HTTPServer]
ListenAddress = "{NODE}:19704"
[HTTPServer.Auth]
BearerToken = "node"
[Profiling]
AggregationIntervalSeconds = 1
[Storage.LocalFile]
Path = ""
[Storage.Elasticsearch]
{storage}''')
    (work / 'huatuo-apiserver.conf').write_text(f'''[APIServer]
ListenAddress = "127.0.0.1:12740"
[Agent]
HTTPPort = 19704
[Agent.Auth]
BearerToken = "node"
[Jobs]
StoreDSN = "{work}/jobs.db"
[Jobs.Controller]
StatusPollIntervalSeconds = 1
[Grafana]
DashboardBaseURL = "{GRAFANA}/d"
[[Auth.Users]]
ID = "summary"
BearerToken = "summary"
Admin = true
[[Auth.Users]]
ID = "owner"
BearerToken = "owner"
Permissions = ["/v1/profiling", "/v1/profiling/**", "GET /v1/grafana/profiling/options"]
[[Auth.Users]]
ID = "other"
BearerToken = "other"
Permissions = ["/v1/profiling", "/v1/profiling/**"]
[Elasticsearch]
{storage}''')


def job(kind='recording', stop=False, outcome='completed', owner='owner', mode='oncpu', pause_writer=None, host=NODE):
    body = dict(hostname=host, duration_seconds=30 if stop else 5,
                scope='host', type='cpu', language='c', mode=mode)
    if kind is not None:
        body['result_kind'] = kind
    created = api('', 'POST', body, token=owner, status=201)['data']
    kind = kind or 'summary'
    assert created['result_kind'] == kind and not created.get('result_url'), created
    path = '/' + created['request_id']
    for _ in range(80):
        current = api(path, token=owner)['data']
        if current['status'] == 'terminal':
            break
        if pause_writer is not None and current['status'] == 'running':
            # Leave an observable gap between two bursts of the same process.
            pause_writer()
            pause_writer = None
        if stop and current['status'] == 'running':
            time.sleep(2)
            api(path + '/stop', 'POST', token=owner)
            stop = False
        time.sleep(.5)
    assert current['terminal']['outcome'] == outcome, current
    assert current['result_kind'] == kind, current
    if kind == 'recording':
        assert bool(current.get('result_url')) == (outcome == 'completed'), current
    listed = next(item for item in api('', token=owner)['data']['items'] if item['request_id'] == created['request_id'])
    assert listed['result_kind'] == kind and not listed.get('result_url'), listed
    print('platform', path, kind, outcome, flush=True)
    return current


def record_with_pause(writer):
    pause = None

    def pause_writer():
        nonlocal pause
        time.sleep(1.75)
        writer.send_signal(signal.SIGSTOP)
        try:
            _, status = os.waitpid(writer.pid, os.WUNTRACED)
            assert os.WIFSTOPPED(status), status
            start = time.time_ns() // 1_000_000
            time.sleep(.55)
            pause = (start, time.time_ns() // 1_000_000)
        finally:
            writer.send_signal(signal.SIGCONT)

    item = job(pause_writer=pause_writer)
    assert pause is not None
    print('Writer stopped between', *pause, flush=True)
    return item, pause


@contextmanager
def blocked(index, action):
    url = ES + index + '/_settings'
    http(url, 'PUT', {'index.blocks.' + action: True})
    try:
        yield
    finally:
        http(url, 'PUT', {'index.blocks.' + action: False})


def verify_recording(item, published=True):
    task = item['request_id']
    api('/' + task + '/raw', status=404)
    trace = api('/' + task + '/results/recording', status=200 if published else 404)
    if published:
        assert isinstance(trace, bytes) and trace
    http(ES + MAIN + '/_doc/profiling-publication:' + task, status=404)
    http(ES + RECORDINGS + '/_doc/' + task + ':native.oncpu:1:published', status=200 if published else 404)


# Wire fields used by Grafana, from the vendored querier/v1 protobuf.
def wire():
    schema = descriptor_pb2.FileDescriptorProto(name='recording.proto', syntax='proto3')
    query = schema.message_type.add(name='Query')
    for i, name in enumerate(('profile', 'selector', 'start', 'end'), 1):
        query.field.add(name=name, number=i, type=9 if i <= 2 else 3, label=1)
    query.field.add(name='step', number=6, type=1, label=1)
    schema.message_type.add(name='Graph').field.add(name='total', number=3, type=3, label=1)
    schema.message_type.add(name='Reply').field.add(name='graph', number=1, type=11, type_name='.Graph', label=1)
    pool = descriptor_pool.DescriptorPool()
    pool.Add(schema)
    return [message_factory.GetMessageClass(pool.FindMessageTypeByName(name)) for name in ('Query', 'Reply')]


Query, Reply = wire()


def verify_truncated_comm():
    # The kernel only retains the first byte of the final three-byte character.
    name = ('x' * 14 + '中').encode()
    command = f"open('/proc/self/comm', 'wb').write({name!r})\nwhile True: pass"
    with process(sys.executable, '-c', command) as worker:
        for _ in range(50):
            saved = Path(f'/proc/{worker.pid}/comm').read_bytes().rstrip(b'\n')
            if saved == name[:15]:
                break
            time.sleep(.05)
        assert saved == name[:15], saved
        item = job()
    verify_recording(item)
    bounds = parse_qs(urlparse(item['result_url']).query)
    start, end = int(bounds['from'][0]), int(bounds['to'][0])
    task = item['request_id']
    label = f'[comm bytes: 0x{saved.hex()}]'
    selector = f'id="{task}",pid="{worker.pid}"'
    names = api('/recordings/labels?' + urlencode(dict(query='{' + selector + '}', label='comm', start=start, end=end)))
    assert names == [label], names
    request = Query(profile=PROFILE, selector='{' + selector + ',comm="' + label + '"}', start=start, end=end)
    total = Reply.FromString(api(RPC + 'SelectMergeStacktraces', 'POST', request.SerializeToString())).graph.total
    assert total > 0
    print('Truncated comm selected', label, 'CPU ns', total, flush=True)


def check_access(item):
    job_id = item['request_id']
    params = parse_qs(urlparse(item['result_url']).query)
    assert urlparse(item['result_url']).path == '/d/continuous-profiling'
    assert params['var-task_id'] == [job_id] and params['var-type'] == ['native.oncpu']
    assert params['var-hostname'] == [NODE] and params['var-region'] == ['test']
    api('/' + job_id + '/results/recording', token='other', status=403)
    for rpc in ('SelectMergeStacktraces', 'SelectSeries'):
        req = Query(profile=PROFILE, selector='{id="' + job_id + '"}',
                    start=int(params['from'][0]), end=int(params['to'][0]))
        if rpc == 'SelectSeries':
            req.step = .01
        raw = req.SerializeToString()
        for user, code in [(None, 401), ('other', 403), ('owner', 200)]:
            api(RPC + rpc, 'POST', raw, token=user, status=code)
        req.selector = '{id="' + job_id + '",comm="yes"}'
        api(RPC + rpc, 'POST', req.SerializeToString(), token='other', status=403)
        for selector in ('{id=~".*"}', '{id="' + job_id + '",cpu=~".*"}', '{id="' + job_id + '",unknown="yes"}'):
            req.selector = selector
            api(RPC + rpc, 'POST', req.SerializeToString(), status=400)
    api('/flamegraph/querier.v1.QuerierService/SelectMergeStacktraces', 'POST', b'', status=403)
    print('both RPCs checked for owner, other user, anonymous and broad selector', flush=True)


@contextmanager
def grafana(work):
    prov = work / 'provisioning'
    boards = prov / 'dashboards'
    boards.mkdir(parents=True)
    sources = prov / 'datasources'
    sources.mkdir()
    work.chmod(0o755)
    shutil.copy(BOARDS / 'dashboards/dashboad.yaml', boards)
    shutil.copy(BOARDS / 'dashboards/continuous-profiling.json', boards)
    shutil.copy(BOARDS / 'recording/datasource.yaml', sources)
    # The original summary panels use their own data sources and identity.
    summary = (BOARDS / 'datasources/pyroscope.yaml').read_text()
    (sources / 'pyroscope.yaml').write_text(summary.replace('REPLACE_WITH_RANDOM_HEX', 'summary', 2).replace('REPLACE_WITH_RANDOM_HEX', 'owner'))
    es = (BOARDS / 'datasources/elasticsearch.yaml').read_text()
    (sources / 'elasticsearch.yaml').write_text(
        es.replace('http://localhost:9200', ES.rstrip('/')).replace('huatuo_bamai*', MAIN))
    container = subprocess.check_output([
        'docker', 'run', '-d', '--network=host', '-v', f'{prov}:/etc/grafana/provisioning:ro',
        '-e', 'GF_SERVER_HTTP_ADDR=127.0.0.1', '-e', 'GF_SERVER_HTTP_PORT=13000',
        '-e', 'GF_AUTH_ANONYMOUS_ENABLED=true', '-e', 'GF_AUTH_ANONYMOUS_ORG_ROLE=Viewer',
        '-e', 'GF_INSTALL_PLUGINS=yesoreyeram-infinity-datasource 3.4.1,volkovlabs-echarts-panel 7.2.2',
        '-e', 'GF_PLUGINS_PREINSTALL_DISABLED=true', '-e', 'HUATUO_RECORDING_TOKEN=owner',
        'grafana/grafana-oss:12.0.3'], text=True).strip()
    try:
        wait_ready(GRAFANA + '/api/dashboards/uid/continuous-profiling')
        yield
    except Exception:
        subprocess.run(['docker', 'logs', '--tail', '30', container], check=False)
        raise
    finally:
        subprocess.run(['docker', 'rm', '-f', container], check=True)


def panel_query(uid, kind=None):
    def matches(response):
        if '/api/ds/query' not in response.url:
            return False
        query = response.request.post_data_json['queries'][0]
        return query.get('datasource', {}).get('uid') == uid and (kind is None or query.get('queryType') == kind)
    return matches


def verify_summary(page, item):
    assert urlparse(item['result_url']).path == '/d/continuous-profiling'
    assert parse_qs(urlparse(item['result_url']).query)['var-hostname'] == [NODE]
    seen = []
    page.on('request', lambda r: seen.append(r.post_data_json['queries'][0]['datasource']['uid']) if '/api/ds/query' in r.url else None)
    with page.expect_response(panel_query('huatuo-apiserver-pyroscope', 'profile')) as graph:
        page.goto(item['result_url'])
    result = graph.value
    assert item['request_id'] in result.request.post_data_json['queries'][0]['labelSelector']
    assert result.ok, result.text()[:900]
    assert result.json()['results']['A']['frames'][0]['data']['values'][1][0] > 0
    assert 'huatuo-oncpu-recordings' not in seen, seen
    print('Summary loaded on Continuous Profiling without recording queries', flush=True)


def verify_discovery(page, item, offcpu, foreign):
    ids = [item['request_id'], foreign['request_id']]
    bounds = parse_qs(urlparse(item['result_url']).query)
    whole = {'from': bounds['from'][0], 'to': int(time.time()*1000)}
    endpoint = 'http://127.0.0.1:12740/v1/grafana/profiling/options?'
    def options(field, **other):
        return [v['value'] for v in http(endpoint + urlencode(dict(whole, field=field, **other)), token='owner')]

    http(endpoint + urlencode(dict(whole, field='region')), token='other', status=403)
    assert options('hostname', region='nonexistent') == []
    assert options('hostname', region='') == []
    assert options('id', type='') == []
    assert options('profile_type', region='test', hostname=NODE, scope='container') == []
    assert options('id', type='native.oncpu', scope='host', hostname='missing') == []
    available = options('id', type='native.oncpu', region='test', hostname=NODE, scope='host')
    assert ids[0] in available and ids[1] not in available, available
    off = 'process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds'
    assert set(options('profile_type', region='test', hostname=NODE, scope='host')) == {PROFILE, off, 'native.oncpu'}
    assert options('id', type=off, region='test', hostname=NODE, scope='host') == [offcpu['request_id']]

    # Only the recording overlaps. Start without any variable or task in the URL.
    bare = GRAFANA + '/d/continuous-profiling?'
    recording = panel_query('huatuo-oncpu-recordings', 'profile')
    summary = panel_query('huatuo-apiserver-pyroscope', 'profile')
    with page.expect_response(recording) as fg:
        page.goto(bare + urlencode({'from': whole['from'], 'to': bounds['to'][0]}))
    assert ids[0] in fg.value.request.post_data_json['queries'][0]['labelSelector']
    assert fg.value.ok, fg.value.text()[:800]
    page.get_by_text('OnCPU · Recording', exact=True).first.wait_for()
    assert page.get_by_text('Recording ID', exact=True).count() == 0
    assert page.get_by_text(NODE, exact=True).count() > 0
    print('Recording discovered without a summary or supplied variables', flush=True)

    # Keep the host and expand the date range to include both kinds of summary.
    with page.expect_response(recording) as fg:
        page.goto(bare + urlencode(dict(whole, **{'var-type': 'native.oncpu'})))
    assert fg.value.ok, fg.value.text()[:800]
    unfiltered = fg.value.json()['results']['A']['frames'][0]['data']['values'][1][0]
    page.get_by_role('button', name='Filter comm', exact=True).click()
    trend = panel_query('huatuo-oncpu-recordings', 'metrics')
    with page.expect_response(recording) as picked, page.expect_response(trend) as buckets:
        page.get_by_role('option', name='yes', exact=True).click()
    for response in (picked.value, buckets.value):
        assert response.ok, response.text()[:800]
        assert ',comm="yes"' in response.request.post_data_json['queries'][0]['labelSelector']
    filtered = picked.value.json()['results']['A']['frames'][0]['data']['values'][1][0]
    points = buckets.value.json()['results']['A']['frames'][0]['data']['values'][1]
    assert 0 < filtered == sum(points) <= unfiltered
    print('Selected comm=yes', filtered, 'of', unfiltered, flush=True)
    windows = panel_query('huatuo-bamai-es')
    panel = page.locator('[data-griditem-key="grid-item-2"]').first
    for choice, matcher in [('OffCPU · Summary', summary), ('OnCPU · Summary', summary), ('OnCPU · Recording', recording)]:
        page.get_by_text('Profile type', exact=True).first.locator('..').get_by_role('combobox').click()
        series = windows if matcher is summary else trend
        with page.expect_response(matcher) as graph, page.expect_response(series) as chart:
            page.get_by_text(choice, exact=True).last.click()
        result = graph.value
        assert result.ok, result.text()[:800]
        assert chart.value.ok, chart.value.text()[:800]
        selected = result.request.post_data_json['queries'][0]
        assert ',comm=' not in selected['labelSelector'], selected
        assert selected['profileTypeId'] == (off if choice.startswith('Off') else PROFILE)
        if choice.startswith('Off'):
            assert offcpu['request_id'] in selected['labelSelector']
        total = result.json()['results']['A']['frames'][0]['data']['values'][1][0]
        assert total > 0
        frames = chart.value.json()['results']['A']['frames']
        target = chart.value.request.post_data_json['queries'][0]
        if matcher is summary:
            # A failed switch can leave the last recording visible under the new title.
            task = selected['labelSelector'].split(',id="')[1].split('"')[0]
            assert task in target['query'].replace('\\', ''), target
            assert any(sum(v or 0 for v in f['data']['values'][1]) > 0 for f in frames), frames
            for legend in ('Profiling windows', 'Dropped samples (collection)'):
                panel.get_by_text(legend, exact=True).first.wait_for()
        else:
            assert target['labelSelector'] == selected['labelSelector']
            assert sum(frames[0]['data']['values'][1]) == total
        panel.locator('.u-over').first.wait_for()
        if directory := os.environ.get('HUATUO_BROWSER_EVIDENCE'):
            page.get_by_role('button', name='Filter comm', exact=True).wait_for()
            page.wait_for_timeout(600)
            page.screenshot(path=Path(directory) / (choice.replace(' · ', '-').lower() + '.png'))
        print('Switched', choice, selected['labelSelector'], flush=True)
    print('Single-panel selection and filter reset OK', flush=True)

    # No container profiles were collected. A blank Task ID must not
    # produce an unconstrained summary request or replay the host selection.
    reads = []
    def track(request):
        if '/api/ds/query' in request.url:
            uid = request.post_data_json['queries'][0]['datasource']['uid']
            if uid in ('huatuo-bamai-es', 'huatuo-apiserver-pyroscope', 'huatuo-oncpu-recordings'):
                reads.append(uid)
    page.on('request', track)
    try:
        page.get_by_text('Scope', exact=True).first.locator('..').get_by_role('combobox').click()
        page.get_by_text('container', exact=True).last.click()
        page.get_by_text('No profiles in this scope and time range', exact=True).first.wait_for()
        page.locator('[data-griditem-key="grid-item-1"]').first.wait_for(state='hidden')
        assert not reads, reads
    finally:
        page.remove_listener('request', track)
    print('Empty scope does not query any profile data source', flush=True)


def verify_browser(page, item, foreign, pause):
    job_id = item['request_id']
    page.set_default_timeout(20000)

    def query(kind):
        return panel_query('huatuo-oncpu-recordings', kind)

    def open_recording(recording):
        page.goto(recording['result_url'])

    plot_area = page.locator('[data-griditem-key="grid-item-2"] .u-over').first

    def inspect(action, view, labels='', empty=False):
        selector = '{id="' + job_id + '"' + labels + '}'
        with page.expect_response(query('profile')) as fg, page.expect_response(query('metrics')) as ts:
            action()
        params = fg.value.request.post_data_json
        start, end = int(params['from']), int(params['to'])
        for result in (fg.value, ts.value):
            assert result.ok, result.text()[:900]
            request = result.request.post_data_json
            assert (int(request['from']), int(request['to'])) == (start, end)
            assert request['queries'][0]['labelSelector'] == selector, request
        values = fg.value.json()['results']['A']['frames'][0]['data']['values']
        points = ts.value.json()['results']['A']['frames'][0]['data']['values']
        if labels:
            req = Query(profile=PROFILE, selector=selector, start=start, end=end)
            total = Reply.FromString(api(RPC + 'SelectMergeStacktraces', 'POST', req.SerializeToString())).graph.total
        else:
            path = f'/{job_id}/results/recording/flamegraph?time_basis=unix_ms&start={start}&end={end}'
            total = Reply.FromString(api(path)).graph.total
        assert total == values[1][0] == sum(values[2]) == sum(points[1])
        if empty:
            assert total == 0 and points == [[], []], points
        else:
            assert total > 0
        plot_area.wait_for()
        page.get_by_text('OnCPU · Recording', exact=True).first.wait_for()
        page.wait_for_timeout(700)
        print('Grafana', start, end, 'buckets', len(points[0]), 'CPU ns', total, flush=True)
        if directory := os.environ.get('HUATUO_BROWSER_EVIDENCE'):
            page.screenshot(path=Path(directory) / (view + '.png'))
        return start, end, total, points[0]

    # This range is independent of the dashboard URL and of the host wall clock.
    full_path = f'/{job_id}/results/recording/flamegraph?time_basis=elapsed_ns&start=0&end=9223372036854775807'
    full_weight = Reply.FromString(api(full_path)).graph.total
    start, end, total, _ = inspect(lambda: open_recording(item), 'full')
    assert total == full_weight, (start, end, total, full_weight)
    with blocked(RECORDINGS, 'read'):
        api(full_path, status=503)
    assert Reply.FromString(api(full_path)).graph.total == full_weight
    assert api('/' + job_id)['data']['terminal']['outcome'] == 'completed'
    print('Full capture via elapsed_ns and Grafana agree, CPU ns', full_weight, flush=True)

    def drag(left, right):
        plot = plot_area.bounding_box()
        y = plot['y'] + plot['height'] / 2

        def x(ms):
            return plot['x'] + plot['width'] * (ms - start) / (end - start)

        page.mouse.move(x(left), y)
        page.mouse.down()
        page.mouse.move(x(right), y, steps=10)
        page.mouse.up()
        page.mouse.move(510, 39)

    def pick_comm(value):
        page.get_by_role('button', name='Filter comm', exact=True).click()
        page.get_by_role('option', name=value, exact=True).click()

    # Host-wide bucket density is unrelated to the writer's pause.
    stopped, resumed = pause
    left, right = max(start + 100, stopped - 1100), min(end - 100, resumed + 1100)
    assert left + 200 < stopped < resumed < right - 200, (start, end, pause)
    lo, hi, selected, _ = inspect(lambda: drag(left, right), 'selected')
    assert start < lo < hi < end and 0 < selected < total
    start, end = lo, hi
    match = ',comm="yes"'
    lo, hi, filtered, stamps = inspect(lambda: pick_comm('yes'), 'filtered', match)
    assert (lo, hi) == (start, end) and filtered <= selected
    midpoint = (stopped + resumed) // 2
    left = max(t for t in stamps if t <= midpoint)
    right = min(t for t in stamps if t > midpoint)
    print('Filtered gap', left, right, flush=True)
    assert right - left >= 500, (left, right)
    filtered_url = page.url
    lo, hi, _, _ = inspect(lambda: drag(stopped + 90, resumed - 90), 'empty', match, empty=True)
    assert left < lo < hi < right and stopped < lo < hi < resumed
    assert parse_qs(urlparse(page.url).query)['var-task_id'] == [job_id]
    lo, hi, recovered, stamps = inspect(lambda: page.goto(filtered_url), 'recovered', match)
    assert (lo, hi, recovered) == (start, end, filtered)
    middle = stamps[len(stamps) // 4]
    lo, hi, narrow, _ = inspect(lambda: drag(middle - 20, middle + 20), 'narrow', match)
    assert start < lo < hi < end and 0 < narrow < filtered
    assert 25 <= hi - lo <= 55, (lo, hi)
    start, end, cleared, _ = inspect(lambda: pick_comm('all'), 'cleared')
    assert (lo, hi) == (start, end) and cleared >= narrow
    assert parse_qs(urlparse(page.url).query)['var-task_id'] == [job_id]
    print('Label selection, drag and reset agree on both panels', flush=True)

    # A link from another owner cannot be used for either graph or label lookups.
    bounds = parse_qs(urlparse(foreign['result_url']).query)
    selector = '{id="' + foreign['request_id'] + '"}'
    api('/recordings/labels?' + urlencode(dict(query=selector, start=bounds['from'][0],
                                               end=bounds['to'][0])), status=403)
    for rpc in ('SelectMergeStacktraces', 'SelectSeries'):
        req = Query(profile=PROFILE, selector=selector, start=int(bounds['from'][0]), end=int(bounds['to'][0]))
        if rpc == 'SelectSeries':
            req.step = .01
        api(RPC + rpc, 'POST', req.SerializeToString(), status=403)
    print('Foreign recording excluded from options and denied on direct reads', flush=True)


def run(work):
    configure(work)
    with process(BINS / 'huatuo-apiserver', '--config-dir', work):
        wait_ready(API, 'owner')
        print('apiserver ready', flush=True)
        with process(BINS / 'huatuo-bamai', '--config-dir', work, '--disable-kubelet', '--region', 'test',
                     '--tools-bin-dir', BINS, '--bpf-dir', BINS.parent / 'bpf', cwd=BINS.parent), process('yes') as writer:
            wait_ready(f'http://{NODE}:19704/readyz', status=204)
            api('', 'POST', dict(hostname=NODE, duration_seconds=5, scope='host',
                                 type='cpu', language='c', mode='offcpu', result_kind='recording'), status=400)
            for invalid in ('both', 'unknown', ''):
                api('', 'POST', dict(hostname=NODE, duration_seconds=5, scope='host',
                                     type='cpu', language='c', mode='oncpu', result_kind=invalid), status=400)
            with blocked(MAIN, 'write'):
                only_trace, pause = record_with_pause(writer)
            verify_recording(only_trace)
            verify_truncated_comm()
            with blocked(RECORDINGS, 'write'):
                verify_recording(job(outcome='failed'), published=False)
                for kind in (None, 'summary'):
                    legacy = job(kind, host=socket.gethostbyname(NODE))
                    path = '/' + legacy['request_id']
                    assert api(path + '/raw')['data']['items']
                    api(path + '/results/recording', status=404)
            offcpu = job('summary', mode='offcpu')
            foreign = job(owner='other')
            foreign_path = '/' + foreign['request_id'] + '/results/recording'
            assert api(foreign_path, token='other')
            api(foreign_path, status=403)
            stopped = job(stop=True, outcome='stopped')
            # Stopping an active 30 s capture cancels it before publication.
            verify_recording(stopped, published=False)
        print('Agent offline', flush=True)
        http(ES + MAIN + '/_refresh', 'POST')
        http(ES + RECORDINGS + '/_refresh', 'POST')
        legacy = api('/' + legacy['request_id'])['data']
        with grafana(work), sync_playwright() as pw:
            browser = pw.chromium.launch(executable_path=shutil.which('google-chrome'), args=['--no-sandbox'])
            page = browser.new_page(viewport={'width': 1500, 'height': 1050})
            try:
                verify_discovery(page, only_trace, offcpu, foreign)
                verify_summary(page, legacy)
                with blocked(MAIN, 'read'):
                    assert api('/' + only_trace['request_id'])['data']['result_url'] == only_trace['result_url']
                    check_access(only_trace)
                    verify_browser(page, only_trace, foreign, pause)
            except Exception:
                print('Dashboard:', page.url, flush=True)
                if directory := os.environ.get('HUATUO_BROWSER_EVIDENCE'):
                    page.screenshot(path=Path(directory) / 'failure.png')
                raise
            finally:
                browser.close()


if __name__ == '__main__':
    mapping = json.loads(Path('docs/configuration/fine-grained-recordings.json').read_text())
    http(ES + RECORDINGS, 'PUT', mapping)
    try:
        http(ES + MAIN, 'PUT', {'settings': {'number_of_replicas': 0}})
        try:
            with tempfile.TemporaryDirectory() as directory:
                run(Path(directory))
        finally:
            http(ES + MAIN, 'DELETE')
    finally:
        http(ES + RECORDINGS, 'DELETE')
