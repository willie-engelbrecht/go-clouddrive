// Go-CloudDrive admin dashboard charts.
(function () {
  const css = (v) => getComputedStyle(document.documentElement).getPropertyValue(v).trim();
  const fmtBytes = (n) => {
    if (n == null) return "–";
    const u = ["B", "KB", "MB", "GB", "TB"];
    let i = 0;
    while (Math.abs(n) >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return (i === 0 ? n.toFixed(0) : n.toFixed(n < 10 ? 2 : 1)) + " " + u[i];
  };
  const fmtRate = (n) => fmtBytes(n) + "/s";
  // A tile's change in the time range, such as "+12 in the last hour"; as change() in admin.go.
  const change = (d, bytes, label) => {
    if (d == null) return "";
    if (d === 0) return "no change in the " + label;
    return (d > 0 ? "+" : "−") + (bytes ? fmtBytes(Math.abs(d)) : Math.abs(d)) + " in the " + label;
  };
  const fmtMs = (n) => (n == null ? "–" : n.toFixed(n < 10 ? 1 : 0) + " ms");
  // The device filter reloads the page with ?device=&range=; the range buttons keep the URL in step.
  const params = new URLSearchParams(location.search);
  const device = params.get("device") || "";
  let range = ["15m", "1h", "24h", "7d", "30d"].includes(params.get("range")) ? params.get("range") : "1h";
  const charts = {};

  Chart.defaults.font.family = getComputedStyle(document.body).fontFamily;
  Chart.defaults.color = css("--text-secondary");

  function timeLabel(ts, bucket) {
    const d = new Date(ts);
    if (bucket >= 3600) return d.toLocaleDateString(undefined, { month: "short", day: "numeric" }) + " " + d.toLocaleTimeString([], { hour: "2-digit" });
    if (bucket < 60) return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
    return d.toLocaleDateString(undefined, { month: "short", day: "numeric" }) + " " + d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  }

  // whole: axis steps are whole numbers (counts, bytes), so labels never repeat after rounding.
  function lineChart(id, series, fmt, whole) {
    const ctx = document.getElementById(id);
    return new Chart(ctx, {
      type: "line",
      data: { labels: [], datasets: series.map((s) => ({
        label: s.label, data: [], borderColor: css(s.color), backgroundColor: css(s.color),
        borderWidth: 2, pointRadius: 0, pointHoverRadius: 5, pointHoverBorderWidth: 2,
        pointHoverBorderColor: css("--surface-1"), cubicInterpolationMode: "monotone", spanGaps: false,
      })) },
      options: {
        responsive: true, maintainAspectRatio: false, animation: false,
        interaction: { mode: "index", intersect: false },
        plugins: {
          legend: { display: series.length > 1, position: "top", align: "end",
            labels: { boxWidth: 12, boxHeight: 2, color: css("--text-primary") } },
          tooltip: { callbacks: { label: (c) => " " + c.dataset.label + ": " + fmt(c.parsed.y) } },
        },
        scales: {
          x: { grid: { display: false }, ticks: { maxTicksLimit: 8, maxRotation: 0 } },
          y: { beginAtZero: true, grid: { color: css("--grid") }, border: { display: false },
            ticks: { maxTicksLimit: 5, precision: whole ? 0 : undefined, callback: (v) => fmt(v) } },
        },
      },
    });
  }

  function set(chart, labels, data) {
    chart.data.labels = labels;
    data.forEach((d, i) => (chart.data.datasets[i].data = d));
    chart.update();
  }

  // One server-sent event every 2 s: tiles and live counters, plus the chart
  // series when a new minute has been stored.
  function show(m) {
    const t = m.totals;
    document.querySelectorAll("[data-t]").forEach((el) => (el.textContent = t[el.dataset.t]));
    document.querySelectorAll("[data-b]").forEach((el) => (el.textContent = fmtBytes(t[el.dataset.b])));
    document.querySelectorAll("[data-c]").forEach((el) => (el.textContent = change(t[el.dataset.c], "cb" in el.dataset, t.Range)));
    document.querySelectorAll("[data-range]").forEach((el) => (el.textContent = t.Range));
    const live = m.live;
    document.getElementById("live-lat").textContent = fmtMs(live.latency_ms);
    document.getElementById("live-active").textContent = live.recent_uploads + live.recent_downloads;
    document.getElementById("live-active-s").textContent = live.recent_uploads + " up · " + live.recent_downloads + " down in the last minute";
    const s = m.series;
    if (!s) return;
    const labels = s.ts.map((ts) => timeLabel(ts, s.bucket_seconds));
    set(charts.bw, labels, [s.in_rate, s.out_rate]);
    set(charts.lat, labels, [s.latency]);
    set(charts.files, labels, [s.files]);
    set(charts.xfer, labels, [s.uploads, s.downloads]);
  }

  let stream;
  function connect() {
    if (stream) stream.close();
    stream = new EventSource("/admin/api/stream?range=" + range + "&device=" + encodeURIComponent(device));
    stream.onmessage = (e) => show(JSON.parse(e.data));
  }

  const perMin = (v) => (v == null ? "–" : (Number.isInteger(v) ? v : v.toFixed(1)) + " /min");
  charts.bw = lineChart("c-bw", [{ label: "In (upload)", color: "--series-1" }, { label: "Out (download)", color: "--series-2" }], fmtRate, true);
  charts.lat = lineChart("c-lat", [{ label: "Latency", color: "--series-1" }], fmtMs);
  charts.files = lineChart("c-files", [{ label: "Files", color: "--series-1" }], (v) => (v == null ? "–" : Math.round(v).toLocaleString()), true);
  charts.xfer = lineChart("c-xfer", [{ label: "Uploads", color: "--series-1" }, { label: "Downloads", color: "--series-2" }], perMin);

  function showRange() {
    document.querySelectorAll("#range button").forEach((x) => x.classList.toggle("on", x.dataset.r === range));
    document.getElementById("range-field").value = range;
  }
  document.querySelectorAll("#range button").forEach((b) =>
    b.addEventListener("click", () => {
      range = b.dataset.r;
      showRange();
      params.set("range", range);
      history.replaceState(null, "", "?" + params);
      connect();
    }));
  document.getElementById("device").addEventListener("change", () => document.getElementById("filter").submit());
  showRange();
  connect();
})();
