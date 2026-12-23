// Runs before the page is drawn, so a chosen theme does not flash.
try {
  const t = localStorage.getItem("agentlog.theme");
  if (t) document.documentElement.dataset.theme = t;
} catch { /* private window */ }
