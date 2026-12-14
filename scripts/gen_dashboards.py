#!/usr/bin/env python3
"""Generate the provisioned Grafana dashboards.

Dashboard JSON is long and repetitive; generating it keeps panel IDs,
datasource references and grid positions consistent. CI regenerates the
files and fails if the committed copies differ.

    python3 scripts/gen_dashboards.py deploy/grafana/dashboards
"""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

PROM = {"type": "prometheus", "uid": "prometheus"}
LOKI = {"type": "loki", "uid": "loki"}
TEMPO = {"type": "tempo", "uid": "tempo"}

Panel = dict[str, Any]


class Layout:
    """Places panels left to right on Grafana's 24-column grid."""

    def __init__(self) -> None:
        self.x = 0
        self.y = 0
        self.row_h = 0
        self.next_id = 1
        self.panels: list[Panel] = []

    def add(self, panel: Panel, w: int = 12, h: int = 8) -> None:
        if self.x + w > 24:
            self.x, self.y, self.row_h = 0, self.y + self.row_h, 0
        panel["id"] = self.next_id
        panel["gridPos"] = {"x": self.x, "y": self.y, "w": w, "h": h}
        self.next_id += 1
        self.x += w
        self.row_h = max(self.row_h, h)
        self.panels.append(panel)

    def row(self, title: str) -> None:
        if self.x:
            self.x, self.y, self.row_h = 0, self.y + self.row_h, 0
        self.panels.append({
            "id": self.next_id, "type": "row", "title": title, "collapsed": False,
            "gridPos": {"x": 0, "y": self.y, "w": 24, "h": 1}, "panels": [],
        })
        self.next_id += 1
        self.y += 1


def target(expr: str, legend: str = "", ref: str = "A", exemplar: bool = False, instant: bool = False) -> dict[str, Any]:
    t: dict[str, Any] = {"datasource": PROM, "expr": expr, "refId": ref, "legendFormat": legend or "__auto"}
    if exemplar:
        t["exemplar"] = True
    if instant:
        t["instant"] = True
        t["range"] = False
    return t


# Exemplars: only from spans that survived tail sampling (the collector's
# spanmetrics/exemplars connector, namespace traces.kept), so each one names
# a trace Tempo stored. The series itself counts only kept traces, which are
# mostly errors and slow requests, so it is hidden: only its exemplar dots
# are drawn.
EXEMPLAR_LEGEND = "stored traces"


def exemplar_target(sel: str, ref: str) -> dict[str, Any]:
    expr = (f'histogram_quantile(0.95, sum by (le) (rate(traces_kept_duration_seconds_bucket{{{sel},'
            f'span_kind="SPAN_KIND_SERVER",span_name!~".* /admin/.*"}}[$__rate_interval])))')
    return target(expr, EXEMPLAR_LEGEND, ref, exemplar=True)


def hide_series(panel: Panel, legend: str) -> None:
    panel["fieldConfig"]["overrides"].append({
        "matcher": {"id": "byName", "options": legend},
        "properties": [{"id": "custom.hideFrom", "value": {"legend": True, "tooltip": True, "viz": True}}],
    })


def timeseries(title: str, targets: list[dict[str, Any]], unit: str = "short", desc: str = "",
               stack: bool = False, thresholds: list[tuple[float, str]] | None = None,
               min_: float | None = None, max_: float | None = None) -> Panel:
    defaults: dict[str, Any] = {
        "unit": unit,
        "custom": {
            "drawStyle": "line", "lineWidth": 1, "fillOpacity": 10 if not stack else 60,
            "showPoints": "never", "spanNulls": True,
            "stacking": {"mode": "normal" if stack else "none", "group": "A"},
        },
    }
    if thresholds:
        defaults["custom"]["thresholdsStyle"] = {"mode": "dashed"}
        defaults["thresholds"] = {"mode": "absolute", "steps": [{"color": "green", "value": None}] + [
            {"color": c, "value": v} for v, c in thresholds
        ]}
    if min_ is not None:
        defaults["min"] = min_
    if max_ is not None:
        defaults["max"] = max_
    return {
        "type": "timeseries", "title": title, "description": desc, "datasource": PROM,
        "targets": targets,
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {"legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi", "sort": "desc"}},
    }


def stat(title: str, expr: str, unit: str = "short", desc: str = "",
         steps: list[tuple[float | None, str]] | None = None, decimals: int | None = None) -> Panel:
    defaults: dict[str, Any] = {
        "unit": unit,
        "thresholds": {"mode": "absolute", "steps": [
            {"color": c, "value": v} for v, c in (steps or [(None, "green")])
        ]},
    }
    if decimals is not None:
        defaults["decimals"] = decimals
    return {
        "type": "stat", "title": title, "description": desc, "datasource": PROM,
        "targets": [target(expr, instant=True)],
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                    "colorMode": "background", "graphMode": "none", "textMode": "value"},
    }


def dashboard(uid: str, title: str, desc: str, layout: Layout, variables: list[dict[str, Any]],
              links: list[dict[str, Any]] | None = None, refresh: str = "30s", time_from: str = "now-1h") -> dict[str, Any]:
    return {
        "uid": uid, "title": title, "description": desc,
        "tags": ["otel-stack"], "timezone": "browser", "editable": False,
        "schemaVersion": 41, "version": 1, "refresh": refresh,
        "time": {"from": time_from, "to": "now"},
        "templating": {"list": variables},
        "annotations": {"list": [{
            "builtIn": 1, "datasource": {"type": "grafana", "uid": "-- Grafana --"},
            "enable": True, "hide": True, "iconColor": "rgba(0, 211, 255, 1)",
            "name": "Annotations & Alerts", "type": "dashboard",
        }]},
        "links": links or [{"type": "dashboards", "tags": ["otel-stack"], "asDropdown": True, "title": "Dashboards"}],
        "panels": layout.panels,
    }


def query_var(name: str, label: str, query: str, multi: bool = False, include_all: bool = False) -> dict[str, Any]:
    return {
        "type": "query", "name": name, "label": label, "datasource": PROM,
        "query": {"qryType": 1, "query": query, "refId": "PrometheusVariableQueryEditor-VariableQuery"},
        "definition": query, "refresh": 2, "sort": 1, "multi": multi, "includeAll": include_all,
        "current": {}, "options": [],
    }


# --------------------------------------------------------------------------
# Service overview (RED + business metrics + logs, per service)

def services_overview() -> dict[str, Any]:
    sel = 'service_name="$service"'
    # Operator endpoints (/admin/faults) are not user traffic: keep them out
    # of the RED panels, as the SLOs do.
    red = sel + ',http_route!~"/admin/.*"'
    L = Layout()
    L.row("Requests (RED)")
    L.add(timeseries("Request rate by route", [target(
        f"sum by (http_route) (rate(http_server_request_duration_seconds_count{{{red}}}[$__rate_interval]))",
        "{{http_route}}")], unit="reqps", desc="Server requests per second, by matched route."), w=8)
    L.add(timeseries("Error ratio (5xx) by route", [target(
        f'(sum by (http_route) (rate(http_server_request_duration_seconds_count{{{red},http_response_status_code=~"5.."}}[$__rate_interval])) or (0 * sum by (http_route) (rate(http_server_request_duration_seconds_count{{{red}}}[$__rate_interval]))))'
        f" / sum by (http_route) (rate(http_server_request_duration_seconds_count{{{red}}}[$__rate_interval]))",
        "{{http_route}}")], unit="percentunit", min_=0, thresholds=[(0.005, "orange"), (0.05, "red")],
        desc="Share of requests answered with a 5xx. The dashed line is the 0.5% availability budget."), w=8)
    L.add(timeseries("Responses by status code", [target(
        f"sum by (http_response_status_code) (rate(http_server_request_duration_seconds_count{{{red}}}[$__rate_interval]))",
        "{{http_response_status_code}}")], unit="reqps", stack=True), w=8)
    latency = timeseries("Latency p50 / p95 / p99 (exemplars link to traces)", [
        target(f"histogram_quantile(0.50, sum by (le) (rate(http_server_request_duration_seconds_bucket{{{red}}}[$__rate_interval])))", "p50", "A"),
        target(f"histogram_quantile(0.95, sum by (le) (rate(http_server_request_duration_seconds_bucket{{{red}}}[$__rate_interval])))", "p95", "B"),
        target(f"histogram_quantile(0.99, sum by (le) (rate(http_server_request_duration_seconds_bucket{{{red}}}[$__rate_interval])))", "p99", "C"),
        exemplar_target(sel, "D"),
    ], unit="s", thresholds=[(0.3, "red")],
        desc="Server latency. Exemplar dots carry a trace_id: click one to open the trace in Tempo. "
             "They come from traces the collector kept after tail sampling, so every dot opens a stored trace. "
             "Dashed line: 300ms checkout SLO.")
    hide_series(latency, EXEMPLAR_LEGEND)
    L.add(latency, w=12)
    L.add(timeseries("p95 latency by route", [target(
        f"histogram_quantile(0.95, sum by (le, http_route) (rate(http_server_request_duration_seconds_bucket{{{red}}}[$__rate_interval])))",
        "{{http_route}}")], unit="s"), w=12)

    L.row("Dependencies")
    L.add(timeseries("Outgoing call p95 by peer", [target(
        f"histogram_quantile(0.95, sum by (le, server_address) (rate(http_client_request_duration_seconds_bucket{{{sel}}}[$__rate_interval])))",
        "{{server_address}}")], unit="s", desc="Latency this service sees when calling others (client spans)."), w=12)
    L.add(timeseries("Service graph: request rate per edge", [target(
        "sum by (client, server) (rate(traces_service_graph_request_total[2m]))",
        "{{client}} → {{server}}")], unit="reqps",
        desc="Edges derived from 100% of traces by the collector's servicegraph connector "
             "(before tail sampling). A fixed 2m window smooths the connector's periodic flushes."), w=12)
    L.add({
        "type": "nodeGraph", "title": "Service map (from traces)", "datasource": TEMPO,
        "description": "Tempo's service map, drawn from the traces_service_graph_* metrics in Prometheus.",
        "targets": [{"datasource": TEMPO, "refId": "A", "queryType": "serviceMap"}],
        "options": {},
    }, w=24, h=10)

    L.row("Business")
    L.add(timeseries("Orders by outcome", [target(
        "sum by (outcome) (rate(shop_orders_total[$__rate_interval]))", "{{outcome}}")],
        unit="reqps", stack=True), w=8)
    L.add(timeseries("Checkout duration p95 by outcome", [target(
        "histogram_quantile(0.95, sum by (le, outcome) (rate(shop_checkout_duration_seconds_bucket[$__rate_interval])))",
        "{{outcome}}")], unit="s"), w=8)
    L.add(timeseries("Stock by product", [target("min by (product_id) (shop_catalog_stock)", "{{product_id}}")],
        thresholds=[(10, "red")], desc="Dashed line: CatalogStockLow threshold."), w=8)
    L.add(timeseries("Payment gateway p95 by result", [target(
        "histogram_quantile(0.95, sum by (le, payment_result) (rate(shop_payment_duration_seconds_bucket[$__rate_interval])))",
        "{{payment_result}}")], unit="s"), w=8)
    L.add(timeseries("Revenue per minute by tier", [target(
        "sum by (customer_tier) (rate(shop_order_value_sum[$__rate_interval])) * 60", "{{customer_tier}}")],
        unit="currencyUSD", stack=True), w=8)
    L.add(timeseries("Stock reservations by result", [target(
        "sum by (result) (rate(shop_catalog_reservations_total[$__rate_interval]))", "{{result}}")],
        unit="reqps", stack=True), w=8)

    L.row("Runtime")
    L.add(timeseries("Heap in use", [target(f"sum by (service_instance_id) (go_memory_used_bytes{{{sel}}})", "{{service_instance_id}}")], unit="bytes"), w=8)
    L.add(timeseries("Goroutines", [target(f"sum by (service_instance_id) (go_goroutine_count{{{sel}}})", "{{service_instance_id}}")]), w=8)
    L.add(timeseries("Allocation rate", [target(f"sum by (service_instance_id) (rate(go_memory_allocated_bytes_total{{{sel}}}[$__rate_interval]))", "{{service_instance_id}}")], unit="Bps"), w=8)

    L.row("Logs and alerts")
    log_rate = timeseries("Log records by severity ($service)", [target(
        f'sum by (severity_text) (shop:log_records:rate1m{{{sel}}})', "{{severity_text}}")],
        unit="cps", stack=True,
        desc="Log volume per severity, computed from the logs by a Loki ruler recording rule "
             "and remote-written to Prometheus. ShopErrorLogBurst fires on >10 ERROR records in 5m.")
    log_rate["fieldConfig"]["overrides"] = [
        {"matcher": {"id": "byName", "options": sev},
         "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": color}}]}
        for sev, color in (("ERROR", "red"), ("WARN", "orange"), ("INFO", "green"), ("DEBUG", "blue"))
    ]
    L.add(log_rate, w=12)
    L.add({
        "type": "alertlist", "title": "Alerts for $service (Prometheus and Loki rules)", "datasource": None,
        "description": "Firing and pending alerts from both rulers: metric alerts (SLO burn rate, symptoms) "
                       "and LogQL alerts (error-log burst, handler panic).",
        "options": {"alertInstanceLabelFilter": f"{{{sel}}}", "showInstances": True, "maxItems": 20,
                    "sortOrder": 1, "viewMode": "list", "groupMode": "default", "dashboardAlerts": False,
                    "alertName": "", "datasource": "",
                    "stateFilter": {"firing": True, "pending": True, "noData": False, "normal": False, "error": True}},
    }, w=12)
    L.add({
        "type": "logs", "title": "Logs ($service) - expand a line and follow TraceID to Tempo", "datasource": LOKI,
        "targets": [{"datasource": LOKI, "refId": "A", "expr": '{service_name="$service"} | detected_level=~"$level"'}],
        "options": {"showTime": True, "wrapLogMessage": True, "sortOrder": "Descending", "enableLogDetails": True,
                    "dedupStrategy": "none", "prettifyLogMessage": False},
    }, w=24, h=10)

    level = {
        "type": "custom", "name": "level", "label": "Log level", "query": "info,warn,error,debug",
        "multi": True, "includeAll": True, "allValue": ".+",
        "current": {"text": ["All"], "value": ["$__all"]},
        "options": [],
    }
    return dashboard("shop-overview", "Shop services overview",
                     "RED metrics, dependencies, business KPIs, runtime and logs for one service.",
                     L, [query_var("service", "Service", 'label_values(http_server_request_duration_seconds_count{service_namespace="shop"}, service_name)'), level])


# --------------------------------------------------------------------------
# SLOs and error budgets

def slo_dashboard() -> dict[str, Any]:
    s = 'slo="$slo"'
    L = Layout()
    L.row("Objective")
    L.add(stat("Objective", f"slo:objective:ratio{{{s}}}", "percentunit", decimals=2), w=4, h=5)
    L.add(stat("Error ratio (1h)", f"slo:sli_error:ratio_rate1h{{{s}}}", "percentunit", decimals=3,
               steps=[(None, "green"), (0.005, "orange"), (0.05, "red")]), w=5, h=5)
    L.add(stat("Burn rate (1h)", f"slo:sli_error:ratio_rate1h{{{s}}} / on (slo, service_name) slo:error_budget:ratio{{{s}}}",
               "x", decimals=1, steps=[(None, "green"), (1, "orange"), (14.4, "red")],
               desc="1 = spending the budget exactly over 30 days. 14.4 for 1h pages."), w=5, h=5)
    L.add(stat("Budget remaining (3d)",
               f"clamp_min(1 - slo:sli_error:ratio_rate3d{{{s}}} / on (slo, service_name) slo:error_budget:ratio{{{s}}}, -1)",
               "percentunit", decimals=1, steps=[(None, "red"), (0.25, "orange"), (0.5, "green")],
               desc="Share of the error budget left if the last 3 days' error ratio held for the whole SLO period."), w=5, h=5)
    L.add({
        "type": "alertlist", "title": "Firing SLO alerts", "datasource": None,
        "options": {"alertInstanceLabelFilter": "slo=\"$slo\"", "showInstances": True, "maxItems": 10,
                    "sortOrder": 1, "viewMode": "list", "groupMode": "default", "dashboardAlerts": False,
                    "alertName": "", "datasource": "Prometheus",
                    "stateFilter": {"firing": True, "pending": True, "noData": False, "normal": False, "error": True}},
    }, w=5, h=5)

    L.row("Burn rate by window")
    L.add(timeseries("Burn rate - page windows (1h & 5m > 14.4, 6h & 30m > 6)", [
        target(f"slo:sli_error:ratio_rate{w}{{{s}}} / on (slo, service_name) slo:error_budget:ratio{{{s}}}", w, chr(65 + i))
        for i, w in enumerate(["5m", "30m", "1h", "6h"])
    ], unit="x", thresholds=[(6, "orange"), (14.4, "red")]), w=12, h=9)
    L.add(timeseries("Burn rate - ticket windows (1d & 2h > 3, 3d & 6h > 1)", [
        target(f"slo:sli_error:ratio_rate{w}{{{s}}} / on (slo, service_name) slo:error_budget:ratio{{{s}}}", w, chr(65 + i))
        for i, w in enumerate(["2h", "6h", "1d", "3d"])
    ], unit="x", thresholds=[(1, "orange"), (3, "red")]), w=12, h=9)
    L.add(timeseries("Error ratio vs budget", [
        target(f"slo:sli_error:ratio_rate5m{{{s}}}", "error ratio (5m)", "A"),
        target(f"slo:error_budget:ratio{{{s}}}", "budget", "B"),
    ], unit="percentunit", min_=0), w=24, h=8)

    return dashboard("shop-slo", "SLOs & error budgets",
                     "Multi-window, multi-burn-rate view of each SLO (Google SRE workbook).",
                     L, [query_var("slo", "SLO", "label_values(slo:objective:ratio, slo)")], time_from="now-6h")


# --------------------------------------------------------------------------
# Telemetry pipeline health

def pipeline_dashboard() -> dict[str, Any]:
    L = Layout()
    L.row("OpenTelemetry Collector")
    for sig, name in (("spans", "Spans"), ("metric_points", "Metric points"), ("log_records", "Log records")):
        L.add(timeseries(f"{name}: accepted / refused / failed", [
            # receiver="otlp" is the edge: in the scale-out topology the
            # samplers' otlp/loadbalanced receiver sees the same spans again.
            target(f'sum(rate(otelcol_receiver_accepted_{sig}_total{{receiver="otlp"}}[$__rate_interval]))', "accepted", "A"),
            target(f"sum(rate(otelcol_receiver_refused_{sig}_total[$__rate_interval]))", "refused", "B"),
            target(f"sum by (exporter) (rate(otelcol_exporter_send_failed_{sig}_total[$__rate_interval]))", "failed {{exporter}}", "C"),
        ], unit="cps"), w=8)
    L.add(timeseries("Export queue fill", [target(
        "max by (exporter) (otelcol_exporter_queue_size / otelcol_exporter_queue_capacity)", "{{exporter}}")],
        unit="percentunit", min_=0, max_=1, thresholds=[(0.8, "red")],
        desc="Batches waiting in each exporter's sending queue (on disk for Tempo and Loki), as a share of "
             "its capacity. Rising while *sent* is flat: the backend is down and data is buffering "
             "(OTelCollectorExportStalled). Over 80%: OTelCollectorExportQueueNearlyFull pages."), w=8)
    L.add(timeseries("Exporter sent / dropped by a full queue", [
        target("sum by (exporter) (rate(otelcol_exporter_sent_spans_total[$__rate_interval])"
               " or rate(otelcol_exporter_sent_log_records_total[$__rate_interval])"
               " or rate(otelcol_exporter_sent_metric_points_total[$__rate_interval]))", "sent {{exporter}}", "A"),
        target("sum by (exporter) (rate(otelcol_exporter_enqueue_failed_spans_total[$__rate_interval])"
               " or rate(otelcol_exporter_enqueue_failed_log_records_total[$__rate_interval])"
               " or rate(otelcol_exporter_enqueue_failed_metric_points_total[$__rate_interval]))",
               "dropped {{exporter}}", "B"),
    ], unit="cps", desc="Items delivered per exporter, and items refused because the sending queue was full "
                        "(lost). After an outage *sent* spikes while the backlog drains."), w=8)
    L.add(timeseries("Collector memory", [target("max(otelcol_process_memory_rss_bytes)", "rss")], unit="bytes"), w=8)

    L.row("Tail sampling (what Tempo keeps)")
    L.add(stat("Share of spans stored in Tempo",
               'sum(rate(otelcol_exporter_sent_spans_total{exporter="otlp/tempo"}[5m]))'
               ' / clamp_min(sum(rate(otelcol_receiver_accepted_spans_total{receiver="otlp"}[5m])), 1e-9)',
               "percentunit", decimals=1,
               desc="Spans exported to Tempo / spans received. Metrics are computed from all of them."), w=6, h=8)
    L.add(timeseries("Trace decisions: kept vs dropped", [target(
        "sum by (sampled) (rate(otelcol_processor_tail_sampling_global_count_traces_sampled_total[$__rate_interval]))",
        "sampled={{sampled}}")], unit="cps", stack=True,
        desc="One decision per trace, decision_wait after its first span."), w=9, h=8)
    L.add(timeseries("Traces kept by policy", [target(
        'sum by (policy) (rate(otelcol_processor_tail_sampling_count_traces_sampled_total{sampled="true"}[$__rate_interval]))',
        "{{policy}}")], unit="cps",
        desc="A trace can match several policies (an error that is also slow counts for both)."), w=9, h=8)
    L.add(timeseries("Traces held in memory / dropped before decision", [
        target("sum(otelcol_processor_tail_sampling_sampling_traces_on_memory)", "in memory", "A"),
        target("sum(rate(otelcol_processor_tail_sampling_sampling_trace_dropped_too_early_total[$__rate_interval]))",
               "dropped early /s", "B"),
    ], desc="In-memory traces near num_traces, or any early drops, mean the sampler is undersized."), w=24)

    L.row("Scale-out (gateways -> samplers, routed by trace ID)")
    L.add(timeseries("Spans per sampler", [target(
        'sum by (instance) (rate(otelcol_receiver_accepted_spans_total{receiver="otlp/loadbalanced"}[$__rate_interval]))',
        "{{instance}}")], unit="cps",
        desc="Scale-out topology only (empty with a single collector). "
             "Trace IDs hash evenly, so the samplers should take similar shares."), w=8)
    L.add(timeseries("Sampler backends per gateway", [target(
        "min by (instance) (otelcol_loadbalancer_num_backends)", "{{instance}}")], min_=0,
        desc="Sampler endpoints each gateway's DNS resolver found; every gateway must see the same set."), w=8)
    L.add(timeseries("Service-graph edges expiring unpaired", [target(
        "sum(rate(otelcol_connector_servicegraph_expired_edges_total[5m]))"
        " / clamp_min(sum(rate(otelcol_connector_servicegraph_total_edges_total[5m])), 1e-9)",
        "unpaired")], unit="percentunit", min_=0, max_=1,
        desc="~10-15% is normal (root spans). Most edges unpaired means one trace's spans reach "
             "different collectors: OTelCollectorTraceAffinityBroken."), w=8)

    L.row("Backends")
    L.add(timeseries("Scrape targets up", [target("up", "{{job}}")], min_=0, max_=1), w=12)
    L.add(timeseries("Active series in Prometheus", [target("prometheus_tsdb_head_series", "series")]), w=12)
    return dashboard("otel-pipeline", "Telemetry pipeline",
                     "Is telemetry getting through? Collector receive/export rates, queues and backend health.",
                     L, [])


DASHBOARDS = {
    "shop-overview.json": services_overview,
    "slo.json": slo_dashboard,
    "otel-pipeline.json": pipeline_dashboard,
}


def main(out_dir: str) -> None:
    out = Path(out_dir)
    out.mkdir(parents=True, exist_ok=True)
    for name, build in DASHBOARDS.items():
        (out / name).write_text(json.dumps(build(), indent=2, ensure_ascii=False) + "\n")


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "deploy/grafana/dashboards")
