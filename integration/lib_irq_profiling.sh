#!/usr/bin/env bash
# Copyright 2027 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

irq_profile_decode_groups() {
	python3 - "$1" << 'PY'
import ast
import json
import re
import sys

try:
    with open(sys.argv[1]) as source:
        response = json.load(source)
    graph = response["flamegraph"]
    # Go quoted strings include \a, \v, \x and \U escapes absent from JSON.
    pattern = re.compile(r'\[irq_context=(source|victim)(?:,comm=("(?:[^"\\]|\\.)*"|[^,=\[\]"\\]+))?,pid=([0-9]+),irq_vector=([A-Z_0-9]+)\]')
    indices = set(graph["levels"][2]["values"][3::4])
    for index in indices:
        name = graph["names"][index]
        match = pattern.fullmatch(name)
        if match is None:
            raise ValueError(f"invalid IRQ identity group: {name!r}")
        context, comm, pid, vector = match.groups()
        comm = ast.literal_eval(comm) if comm and comm.startswith('"') else comm or ""
        graph["names"][index] = [context, comm, pid, vector]
    print(json.dumps(response))
except (OSError, KeyError, IndexError, TypeError, ValueError, SyntaxError) as error:
    sys.exit(f"decode IRQ flamegraph identity groups: {error}")
PY
}

assert_irq_profile_roots() {
	local result=$1 groups=$2 context=${3:-}
	# The encoded offset is relative to the previous frame's end on the same level.
	irq_profile_decode_groups "$result" | jq -e --argjson groups "$groups" --arg context "$context" '
	def frames($graph; $depth):
	    $graph.levels[$depth].values as $values |
	    [foreach range(0; $values | length; 4) as $i ({end: 0};
		(.end + $values[$i]) as $start |
		$values[$i + 1] as $weight |
		{start: $start, end: ($start + $weight), weight: $weight,
		 name: $graph.names[$values[$i + 3]]})];
	.flamegraph as $graph |
	($groups | with_entries(select($context == "" or .key == $context) | .key = "[irq_context=\(.key)]")) as $expected |
	frames($graph; 1) as $roots |
	frames($graph; 2) as $details |
	([$roots[].name] | sort) == ($expected | keys) and
	($details | length) == ([$expected[] | length] | add) and
	all($roots[];
	    . as $root | $expected[$root.name] as $children |
	    $root.weight == ($children | add) and
	    ([$details[] | select(.start >= $root.start and .end <= $root.end)] as $actual |
		($actual | length) == ($children | length) and
		($actual | map({key: (.name | tojson), value: .weight}) | from_entries) == $children)) and
	($graph.total | tonumber) == ([$expected[] | add] | add) and
	($graph.levels | length) > 3
    ' > /dev/null || {
		printf 'IRQ flamegraph roots, identity groups or weights differ from raw samples: context=%s. Inspect %s and irq-raw.json.\n' \
			"${context:-all}" "$result" >&2
		return 1
	}
}
