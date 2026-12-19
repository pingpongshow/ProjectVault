// Asks before forms marked data-confirm; copies <pre class="copy"> on click.
document.addEventListener('submit', (e) => {
  const msg = e.target.dataset && e.target.dataset.confirm;
  if (msg && !confirm(msg)) e.preventDefault();
});
document.addEventListener('click', (e) => {
  const pre = e.target.closest('pre.copy');
  if (!pre || !navigator.clipboard) return;
  navigator.clipboard.writeText(pre.textContent.trim()).then(() => {
    const old = pre.style.outline; pre.style.outline = '2px solid var(--good)';
    setTimeout(() => { pre.style.outline = old; }, 600);
  });
});
