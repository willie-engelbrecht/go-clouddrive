// Backups page: shows the fields of the chosen provider, and follows a
// running backup.
(() => {
  const form = document.getElementById("s3form");
  const provider = form.elements.provider, limit = form.elements.limit_gb;
  const show = () => {
    const b2 = provider.value === "b2";
    form.querySelectorAll(".for-b2").forEach((e) => { e.hidden = !b2; });
    form.querySelectorAll(".for-other").forEach((e) => { e.hidden = b2; });
    form.elements.endpoint.placeholder = b2 ? "s3.eu-central-003.backblazeb2.com" : "https://s3.example.com";
  };
  show();
  let edited = false;
  form.addEventListener("input", () => { edited = true; });
  provider.addEventListener("change", () => {
    show();
    if (provider.value === "b2" && limit.value === "0") limit.value = "10";
    if (provider.value !== "b2" && limit.value === "10") limit.value = "0";
  });
  if (document.querySelector("[data-running]")) {
    setTimeout(() => { if (!edited) location.replace("/admin/backups"); }, 4000);
  }
})();
