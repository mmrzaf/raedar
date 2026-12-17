// Value formatting for chart axes, tooltips and the heatmap. The units are the
// ones the series API reports: count, percent, ms, bytes, millicores and load.

const BYTE_UNITS = ["B", "KB", "MB", "GB", "TB"];

// trim formats a number with at most `digits` decimals and no trailing zeros.
const trim = (value, digits) => {
  const text = value.toFixed(digits);
  return text.includes(".") ? text.replace(/\.?0+$/, "") : text;
};

const bytes = (value) => {
  let scaled = Math.abs(value);
  let unit = 0;
  while (scaled >= 1024 && unit < BYTE_UNITS.length - 1) {
    scaled /= 1024;
    unit++;
  }
  const sign = value < 0 ? "-" : "";
  return `${sign}${trim(scaled, unit === 0 ? 0 : 1)} ${BYTE_UNITS[unit]}`;
};

const milliseconds = (value) => {
  if (value < 1000) return `${trim(value, 0)} ms`;
  if (value < 10000) return `${trim(value / 1000, 1)} s`;
  return `${trim(value / 1000, 0)} s`;
};

const count = (value) => {
  const size = Math.abs(value);
  if (size >= 1e6) return `${trim(value / 1e6, 1)}M`;
  if (size >= 1e3) return `${trim(value / 1e3, 1)}k`;
  return trim(value, size < 10 && !Number.isInteger(value) ? 1 : 0);
};

// cores shows millicores as cores with two significant digits, matching the
// server's tables.
const cores = (value) => {
  const amount = value / 1000;
  if (amount <= 0) return "0 cores";
  if (amount < 0.01) return "<0.01 cores";
  if (amount < 1) return `${Number(amount.toPrecision(2))} cores`;
  return `${amount.toFixed(2)} cores`;
};

const FORMATTERS = {
  count,
  bytes,
  ms: milliseconds,
  percent: (value) => `${trim(value, value < 10 ? 1 : 0)}%`,
  millicores: cores,
  load: (value) => trim(value, 2),
};

// formatValue renders a value of a series unit; null stays an em dash.
export function formatValue(unit, value) {
  if (value === null || value === undefined || Number.isNaN(value)) return "—";
  return (FORMATTERS[unit] || count)(value);
}

// formatAxis renders an axis tick, which only needs to be short and exact:
// ticks on a quiet container's CPU chart are thousandths of a core, so they
// are not floored like a reading.
export function formatAxis(unit, value) {
  if (unit === "millicores" && value > 0 && value < 10) return `${Number((value / 1000).toPrecision(2))} cores`;
  return formatValue(unit, value);
}
