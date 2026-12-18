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
  const fmtMs = (n) => (n == null ? "–" : n.toFixed(n < 10 ? 1 : 0) + " ms");
  let range = "1h";
  const charts = {};

  Chart.defaults.font.family = getComputedStyle(document.body).fontFamily;
  Chart.defaults.color = css("--text-secondary");

  function timeLabel(ts, bucket) {
    const d = new Date(ts);
    if (bucket >= 3600) return d.toLocaleDateString(undefined, { month: "short", day: "numeric" }) + " " + d.toLocaleTimeString([], { hour: "2-digit" });
    if (range === "1h") return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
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

  function table(el, labels, cols) {
    const rows = labels.map((l, i) => "<tr><td>" + l + "</td>" + cols.map((c) => '<td class="num">' + c.fmt(c.data[i]) + "</td>").join("") + "</tr>");
    document.getElementById(el).innerHTML = "<table><thead><tr><th>Time</th>" +
      cols.map((c) => '<th class="num">' + c.label + "</th>").join("") + "</tr></thead><tbody>" + rows.reverse().join("") + "</tbody></table>";
  }

  function set(chart, labels, data) {
    chart.data.labels = labels;
    data.forEach((d, i) => (chart.data.datasets[i].data = d));
    chart.update();
  }

  async function load() {
    const r = await fetch("/admin/api/metrics?range=" + range, { credentials: "same-origin" });
    if (!r.ok) return;
    const m = await r.json();
    const labels = m.ts.map((t) => timeLabel(t, m.bucket_seconds));
    set(charts.bw, labels, [m.in_rate, m.out_rate]);
    set(charts.lat, labels, [m.latency]);
    set(charts.files, labels, [m.files]);
    set(charts.xfer, labels, [m.uploads, m.downloads]);
    table("t-bw", labels, [{ label: "In", data: m.in_rate, fmt: fmtRate }, { label: "Out", data: m.out_rate, fmt: fmtRate }]);
    table("t-lat", labels, [{ label: "Latency", data: m.latency, fmt: fmtMs }]);
    table("t-files", labels, [{ label: "Files", data: m.files, fmt: (v) => (v == null ? "–" : v) }]);
    table("t-xfer", labels, [{ label: "Uploads", data: m.uploads, fmt: (v) => v.toFixed(1) }, { label: "Downloads", data: m.downloads, fmt: (v) => v.toFixed(1) }]);
    const live = m.live;
    document.getElementById("live-lat").textContent = fmtMs(live.latency_ms);
    document.getElementById("live-active").textContent = live.active_uploads + live.active_downloads;
    document.getElementById("live-active-s").textContent = live.active_uploads + " up · " + live.active_downloads + " down";
  }

  const perMin = (v) => (v == null ? "–" : (Number.isInteger(v) ? v : v.toFixed(1)) + " /min");
  charts.bw = lineChart("c-bw", [{ label: "In (upload)", color: "--series-1" }, { label: "Out (download)", color: "--series-2" }], fmtRate, true);
  charts.lat = lineChart("c-lat", [{ label: "Latency", color: "--series-1" }], fmtMs);
  charts.files = lineChart("c-files", [{ label: "Files", color: "--series-1" }], (v) => (v == null ? "–" : Math.round(v).toLocaleString()), true);
  charts.xfer = lineChart("c-xfer", [{ label: "Uploads", color: "--series-1" }, { label: "Downloads", color: "--series-2" }], perMin);

  document.querySelectorAll("#range button").forEach((b) =>
    b.addEventListener("click", () => {
      document.querySelectorAll("#range button").forEach((x) => x.classList.toggle("on", x === b));
      range = b.dataset.r;
      load();
    }));
  load();
  setInterval(load, 30000);
})();
