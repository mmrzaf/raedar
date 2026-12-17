// The chart groups of the panels: an app, the host, a comparison.
import { fetchEvents, fetchSeries, seriesRef } from "./api.js";
import { drawChart, palette } from "./charts.js";

const range = (container) => [Number(container.dataset.from), Number(container.dataset.to)];

const chartIn = (container, name) => container.querySelector(`[data-chart="${name}"]`);

// settle runs the drawing jobs side by side and reports each failure on its own
// chart, so one failing query does not blank the others.
async function settle(jobs) {
  const results = await Promise.allSettled(jobs.map(({ run }) => run()));
  results.forEach((result, index) => {
    if (result.status === "fulfilled") return;
    console.error("chart:", result.reason);
    const target = jobs[index].target;
    target.replaceChildren(Object.assign(document.createElement("p"), {
      className: "empty", textContent: "This chart could not be loaded.",
    }));
  });
}

// draw loads series and draws them in target; decorate shapes each entry.
// options.marks may be a promise, loaded alongside the series.
const draw = (target, refs, [from, to], options = {}, decorate = (entry) => entry) => ({
  target,
  run: async () => {
    const [answers, marks] = await Promise.all([fetchSeries(refs, from, to), options.marks]);
    const series = answers.map(decorate);
    drawChart(target, series, series[0]?.unit || "count", { range: [from, to], ...options, marks });
  },
});

// slotsOf lists the slots of an app panel: [{id, key}].
const slotsOf = (container) => [...container.querySelectorAll("[data-slot-id]")]
  .map((element) => ({ id: element.dataset.slotId, key: element.dataset.slotKey }));

// appMarks turns the events and incidents of an app into chart marks: deploys
// as dashed neutral lines, warnings and crashes as colored lines, incidents as
// shaded spans. Other events, such as a container starting, are left out.
async function appMarks(app, [from, to], colors) {
  const { events, incidents } = await fetchEvents(app, from, to);
  const tone = (severity) => (severity === "critical" ? colors.crit : colors.warn);
  const seconds = (time) => Date.parse(time) / 1000;
  const lines = (events || [])
    .filter((event) => event.kind === "deploy" || event.kind === "recreated" || event.severity !== "info")
    .map((event) => ({
      ts: seconds(event.ts),
      color: event.severity === "info" ? colors.text : tone(event.severity),
      dashed: event.severity === "info",
      label: event.subject && event.subject !== app && !event.title.includes(event.subject) ? `${event.title} · ${event.subject}` : event.title,
    }));
  const spans = (incidents || []).map((incident) => ({
    from: seconds(incident.opened_at),
    to: incident.resolved_at ? seconds(incident.resolved_at) : null,
    color: tone(incident.severity),
    label: `incident: ${incident.summary} · ${incident.subject}`,
  }));
  return { lines, spans };
}

export async function drawAppCharts(root) {
  const container = root.querySelector(".charts[data-app]");
  if (!container) return;
  const app = container.dataset.app;
  const span = range(container);
  const colors = palette();
  // Marks are context: a failure to load them leaves the charts without.
  const marks = appMarks(app, span, colors).catch((error) => {
    console.error("chart marks:", error);
    return undefined;
  });
  const slots = slotsOf(container);
  const appRefs = (metrics) => metrics.map((metric) => seriesRef("app", app, metric));
  const slotRefs = (metric) => slots.map((slot) => seriesRef("slot", slot.id, metric));
  const named = (entry) => ({ ...entry, label: entry.metric });
  const jobs = [
    draw(chartIn(container, "requests"), appRefs(["2xx", "3xx", "4xx", "5xx"]), span,
      { fill: true, marks }, (entry, index) => ({ ...named(entry), color: colors.status[index] })),
    draw(chartIn(container, "errors"), appRefs(["error_rate"]), span, { marks }, (entry) => ({ ...entry, label: "5xx rate" })),
    draw(chartIn(container, "latency"), appRefs(["p50", "p95", "p99"]), span,
      { marks }, (entry, index) => ({ ...named(entry), color: colors.series[index] })),
  ];
  if (slots.length > 0) {
    jobs.push(
      draw(chartIn(container, "cpu"), slotRefs("cpu"), span, { marks }),
      draw(chartIn(container, "memory"), slotRefs("memory"), span, { marks }),
      {
        target: chartIn(container, "network"),
        run: async () => {
          const [received, sent, resolved] = await Promise.all([fetchSeries(slotRefs("net_rx"), ...span), fetchSeries(slotRefs("net_tx"), ...span), marks]);
          const series = [
            ...received.map((entry) => ({ ...entry, label: `${entry.label} in` })),
            ...sent.map((entry) => ({ ...entry, label: `${entry.label} out`, dash: true })),
          ];
          drawChart(chartIn(container, "network"), series, "bytes", { range: span, marks: resolved });
        },
      });
  }
  await settle(jobs);
}

export async function drawHostCharts(root) {
  const container = root.querySelector(".charts[data-host]");
  if (!container) return;
  const span = range(container);
  const host = (metric) => [seriesRef("host", "", metric)];
  const jobs = [
    draw(chartIn(container, "host-cpu"), host("cpu"), span, { ceiling: 100 }),
    draw(chartIn(container, "host-load"), host("load1"), span),
    draw(chartIn(container, "host-memory"), host("memory"), span),
    draw(chartIn(container, "host-swap"), host("swap"), span),
  ];
  for (const element of container.querySelectorAll("[data-chart^='disk-']")) {
    jobs.push(draw(element, [seriesRef("disk", element.dataset.chart.slice("disk-".length), "used")], span, { ceiling: 100 }));
  }
  await settle(jobs);
}

// drawSparklines turns the data-values of .spark elements into tiny charts:
// a line over a soft area, in the color of the element's text.
export function drawSparklines(root) {
  const NS = "http://www.w3.org/2000/svg";
  const make = (name, attributes) => {
    const node = document.createElementNS(NS, name);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    return node;
  };
  for (const element of root.querySelectorAll(".spark[data-values]")) {
    const values = element.dataset.values.split(",").filter((value) => value !== "").map(Number);
    if (values.length < 2) continue;
    const width = 72;
    const height = 22;
    const peak = Math.max(1, ...values);
    const points = values.map((value, index) => [
      (index / (values.length - 1)) * width,
      height - 2 - (value / peak) * (height - 4),
    ]);
    const line = points.map(([x, y]) => `${x.toFixed(1)},${y.toFixed(1)}`).join(" ");
    const svg = make("svg", { viewBox: `0 0 ${width} ${height}`, preserveAspectRatio: "none", "aria-hidden": "true" });
    svg.append(
      make("polygon", { points: `0,${height} ${line} ${width},${height}`, fill: "currentColor", opacity: "0.14" }),
      make("polyline", { points: line, fill: "none", stroke: "currentColor", "stroke-width": "1.5", "stroke-linejoin": "round", "stroke-linecap": "round", "vector-effect": "non-scaling-stroke" }),
    );
    element.replaceChildren(svg);
  }
}

// drawCompareCharts draws a comparison: for every panel the selected apps
// as lines over their combination as a shaded backdrop, which frames the apps
// without hiding them. All series of a panel come from one request range, so
// their bins line up exactly.
export async function drawCompareCharts(root) {
  const container = root.querySelector(".charts[data-compare]");
  if (!container) return;
  const apps = container.dataset.compare.split(",").filter(Boolean);
  const span = range(container);
  const combined = apps.join(",");
  const panels = [
    ["requests", "requests", "count"],
    ["errors", "error_rate", "percent"],
    ["latency", "p95", "ms"],
    ["cpu", "cpu", "millicores"],
    ["memory", "memory", "bytes"],
    ["bytes", "bytes", "bytes"],
  ];
  await settle(panels.map(([name, metric]) => {
    const target = chartIn(container, name);
    return {
      target,
      run: async () => {
        const refs = apps.map((app) => seriesRef("apps", app, metric));
        if (apps.length > 1) refs.unshift(seriesRef("apps", combined, metric));
        const answers = await fetchSeries(refs, ...span);
        const backdrop = apps.length > 1 ? [{ ...answers.shift(), label: "combined", backdrop: true }] : [];
        const series = [...backdrop, ...answers.map((entry, index) => ({ ...entry, label: apps[index] }))];
        drawChart(target, series, series[0]?.unit || "count", { range: span });
      },
    };
  }));
}
