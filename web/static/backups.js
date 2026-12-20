// Backups pages: show the fields that apply, and follow a running backup or
// restore.
(() => {
  let edited = false;
  const form = document.getElementById("s3form");
  if (form) {
    const provider = form.elements.provider, limit = form.elements.limit_gb, schedule = form.elements.schedule;
    const show = () => {
      const b2 = provider.value === "b2";
      form.querySelectorAll(".for-b2").forEach((e) => { e.hidden = !b2; });
      form.querySelectorAll(".for-other").forEach((e) => { e.hidden = b2; });
      form.querySelectorAll(".for-daily").forEach((e) => { e.hidden = schedule.value !== "daily"; });
      form.elements.endpoint.placeholder = b2 ? "s3.eu-central-003.backblazeb2.com" : "https://s3.example.com";
    };
    show();
    form.addEventListener("input", () => { edited = true; });
    schedule.addEventListener("change", show);
    provider.addEventListener("change", () => {
      show();
      if (provider.value === "b2" && limit.value === "0") limit.value = "10";
      if (provider.value !== "b2" && limit.value === "10") limit.value = "0";
    });
  }
  document.querySelectorAll("form").forEach((f) => f.addEventListener("input", () => { edited = true; }));
  if (document.querySelector("[data-running]")) {
    setTimeout(() => {
      if (!edited) location.replace(location.pathname + location.search.replace(/[?&](ok|err)=[^&]*/g, ""));
    }, 3000);
  }
})();
