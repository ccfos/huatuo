# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

def source: {type: "yesoreyeram-infinity-datasource", uid: "huatuo-mcp-metrics"};
def column($name; $caption; $type): {selector: $name, text: $caption, type: $type};

# Variable queries in Infinity 3.4 have no request range on the backend.
def request($view; $selection; $variable):
  {
    request: "${request:raw}",
    view: $view,
    window: (if $variable then {start: "${__from:date:iso}", end: "${__to:date:iso}"}
      else {start: "${__timeFrom:date:iso}", end: "${__timeTo:date:iso}"} end)
  } + $selection;

def query($ref; $body; $root; $columns):
  {refId: $ref, datasource: source, type: "json", parser: "backend", source: "url", format: "table",
   url: "/v1/grafana/metrics",
   url_options: {method: "POST", body_type: "raw", body_content_type: "application/json", data: ($body | tojson)},
   root_selector: $root, columns: $columns};

def variable($name; $caption; $view; $selection; $multi; $allvalue):
  {name: $name, label: $caption, type: "query", datasource: source, refresh: 2, hide: 0,
   query: {queryType: "infinity", infinityQuery: query("variable"; request($view; $selection; true); "$.rows";
      [column("text"; "__text"; "string"), column("value"; "__value"; "string")])},
   multi: $multi, includeAll: $multi, options: []}
  + (if $multi then {current: {text: "All", value: "$__all"}} else {current: {text: "", value: ""}} end)
  + (if $allvalue == "" then {} else {allValue: $allvalue} end);

def text_variable($name; $caption; $value):
  {name: $name, label: $caption, type: "textbox", query: $value, current: {text: $value, value: $value}};

def field($id; $value): {id: $id, value: $value};

def line_fields:
  {defaults: {custom: {drawStyle: "line", lineWidth: 2, showPoints: "auto", spanNulls: false}},
   overrides: []};
def line_options:
  {legend: {showLegend: true, placement: "bottom", displayMode: "list"}, tooltip: {mode: "multi"}};
def unit_transform($ref; $fields):
  {id: "configFromData", options: {configRefId: $ref,
    applyTo: {id: "byNames", options: {names: $fields}},
    mappings: [{fieldName: "Unit", handlerKey: "unit"}]}};
def plot_columns:
  [column("time"; "Time"; "timestamp"), column("series"; "Series"; "string"), column("value"; "Value"; "number")];
def unified_mode:
  {mode: "${mode:raw}"};
def target_scope:
  {node: "${node:raw}", scope: "${scope:raw}"};
def target_filters:
  target_scope + {container_hostname: "${container_hostname:raw}"};
def unified_selection($metric):
  unified_mode + target_filters + {metric: $metric, series: "${series:csv}", step: "${step:raw}"}
  + (if ($scrapes | length) > 0 then {display: "${display:raw}", scrape_seconds: $scrapes} else {} end);
def unified_unit($ref; $column):
  query($ref; request("unit"; unified_selection("${panel_metric:raw}"); false); "$.rows";
    [column($column; "Unit"; "string")]);
def patterned_properties($pattern; $props):
  {matcher: {id: "byRegexp", options: $pattern}, properties: $props};
def dashed:
  field("custom.lineStyle"; {fill: "dash", dash: [6, 4]});
def reference_style($dash; $color):
  [field("custom.lineStyle"; {fill: "dash", dash: $dash}),
   field("color"; {mode: "fixed", fixedColor: $color}), field("custom.lineWidth"; 1),
   field("custom.showPoints"; "never"), field("custom.spanNulls"; true)];
def unified_plot:
  {id: 1, title: "${panel_metric:text}", type: "timeseries", datasource: source,
   description: "Aggregation reference lines use raw samples; the curve follows Step. Trends & Fluctuations shows the first selected metric and series. Period-over-Period aligns the preceding equal-length window with the selected range.",
   gridPos: {x: 0, y: 0, w: 24, h: 12}, repeat: "panel_metric", repeatDirection: "v",
   targets: [
     query("A"; request("plot"; unified_selection("${panel_metric:raw}"); false); "$.rows"; plot_columns),
     unified_unit("B"; "unit"), unified_unit("C"; "difference")],
   transformations: [unit_transform("B"; ["Value"]),
     {id: "partitionByValues", filter: {id: "byRefId", options: "A"}, options: {fields: ["Series"]}},
     {id: "configFromData", options: {configRefId: "C", applyTo: {id: "byRegexp", options: "^Difference$"},
       mappings: [{fieldName: "Unit", handlerKey: "unit"}]}},
     {id: "prepareTimeSeries", options: {format: "wide"}}],
   options: line_options,
   fieldConfig: (line_fields
     | .overrides = [
       patterned_properties("Average · .+"; reference_style([8, 5]; "#8b98a9")),
       patterned_properties("(Minimum|Maximum) · .+"; reference_style([4, 5]; "#6b7888")),
       patterned_properties("^Change region fill$"; [
	 field("unit"; "suffix: region"), field("min"; 0), field("max"; 1),
	 field("custom.axisPlacement"; "hidden"), field("custom.lineInterpolation"; "stepAfter"),
	 field("custom.lineWidth"; 0), field("custom.fillOpacity"; 22), field("custom.spanNulls"; true),
	 field("custom.showPoints"; "never"), field("color"; {mode: "fixed", fixedColor: "#ffef9e"}),
	 field("custom.hideFrom"; {viz: false, legend: true, tooltip: true})]),
       patterned_properties("^Baseline$"; [dashed, field("color"; {mode: "fixed", fixedColor: "gray"})]),
       patterned_properties("^Current$"; [field("color"; {mode: "fixed", fixedColor: "blue"})]),
       patterned_properties("^Difference$"; [
	 field("color"; {mode: "fixed", fixedColor: "rgba(0,0,0,0)"}),
	 field("custom.axisPlacement"; "hidden"), field("custom.lineWidth"; 0), field("custom.fillOpacity"; 0),
	 field("custom.showPoints"; "never"), field("custom.hideFrom"; {viz: false, legend: true, tooltip: false})])
     ])};
def annotations:
  {list: [
    {name: "Change intervals", enable: true, hide: true, iconColor: "rgba(255, 245, 158, 1)", datasource: source,
     target: (query("changes"; request("annotations"; unified_selection("${panel_metric:csv}"); false); "$.annotations";
	[column("time"; "time"; "timestamp"), column("timeEnd"; "timeEnd"; "timestamp"), column("text"; "text"; "string")])
	| .format = "dataframe")}
  ]};

def mode_variable:
  [
    {text: "Time Series", value: "time_series", selected: true},
    {text: "Aggregation", value: "summary"},
    {text: "Trends & Fluctuations", value: "changes"},
    {text: "Period-over-Period", value: "comparison"}
  ] as $options
  | {name: "mode", label: "Mode", type: "custom",
     query: ($options | map(.text + " : " + .value) | join(",")),
     current: ($options[0] | del(.selected)), options: $options};
def unified_variables:
  [
    mode_variable,
    (variable("region"; "Region"; "region"; {}; false; "") | .allowCustomValue = false),
    (variable("node"; "Node"; "nodes"; {}; false; "") | .allowCustomValue = false),
    {name: "scope", label: "Scope", type: "custom", query: "All : all,Host : host,Container : container",
     current: {text: "All", value: "all"}},
    (variable("container_hostname"; "Container hostname"; "container_hostnames"; target_scope; false; "")
      | .allowCustomValue = false),
    variable("metric"; "Metric"; "metrics"; {}; true; "__all"),
    (variable("panel_metric"; "Displayed metric"; "panels"; (unified_mode + target_filters + {metric: "${metric:csv}"}); true; "")
      | .hide = 2 | .skipUrlSync = true),
    (text_variable("series"; "Series"; "") | .hide = 2),
    (variable("step"; "Step (seconds)"; "steps";
      (unified_mode + {scrape_seconds: $scrapes}); false; "")
      | .allowCustomValue = true)
  ] + (if ($scrapes | length) > 0 then [
    (variable("display"; "Counters"; "display";
      (unified_mode + {metric: "${panel_metric:csv}", scrape_seconds: $scrapes}); false; "")
      | .allowCustomValue = false | .current = {text: "Raw", value: "Raw"})
  ] else [] end);

{
  uid: "huatuo-mcp-metrics", title: "MCP", schemaVersion: 41, version: 1, editable: false, tags: ["huatuo", "mcp"],
  time: {from: "now-1h", to: "now"}, timezone: "browser", refresh: "",
  templating: {list: ([(text_variable("request"; "MCP request"; "") | .hide = 2)] + unified_variables)},
  annotations: annotations,
  panels: [unified_plot]
}
