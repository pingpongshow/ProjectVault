// Asks before forms marked data-confirm; copies <pre class="copy"> on click;
// filters and sorts the project list; edits comments in place; shows what
// the public rules match while they are typed.
document.addEventListener('submit', (e) => {
  const msg = e.target.dataset && e.target.dataset.confirm;
  if (msg && !confirm(msg)) e.preventDefault();
});
document.addEventListener('click', (e) => {
  const pre = e.target.closest('pre.copy');
  if (pre && navigator.clipboard) {
    navigator.clipboard.writeText(pre.textContent.trim()).then(() => {
      const old = pre.style.outline; pre.style.outline = '2px solid var(--good)';
      setTimeout(() => { pre.style.outline = old; }, 600);
    });
  }
  const ed = e.target.closest('[data-edit]');
  if (ed) {
    const c = document.getElementById(ed.dataset.edit);
    const form = c.querySelector('.comment-edit'), text = c.querySelector('.comment-text');
    const open = form.hidden;
    form.hidden = !open; text.hidden = open;
    if (open) form.querySelector('textarea').focus();
  }
  const th = e.target.closest('table.sortable th[data-sort]');
  if (th) sortBy(th);
});

function sortBy(th) {
  const table = th.closest('table'), body = table.tBodies[0];
  const i = [...th.parentNode.children].indexOf(th);
  const num = th.dataset.sort === 'num';
  const dir = th.classList.contains('asc') ? -1 : 1;
  table.querySelectorAll('th').forEach((h) => h.classList.remove('asc', 'desc'));
  th.classList.add(dir === 1 ? 'asc' : 'desc');
  const key = (tr) => { const td = tr.children[i]; return td ? (td.dataset.v ?? td.textContent.trim()) : ''; };
  const rows = [...body.rows].sort((a, b) => {
    const x = key(a), y = key(b);
    return dir * (num ? (Number(x) || 0) - (Number(y) || 0) : x.localeCompare(y, undefined, { sensitivity: 'base' }));
  });
  rows.forEach((r) => body.appendChild(r));
}

const filter = document.getElementById('filter');
if (filter) {
  filter.addEventListener('input', () => {
    const q = filter.value.trim().toLowerCase();
    let shown = 0;
    document.querySelectorAll('#projects tbody tr').forEach((tr) => {
      const ok = !q || (tr.dataset.search || '').toLowerCase().includes(q);
      tr.hidden = !ok; if (ok) shown++;
    });
    const none = document.getElementById('filter-none');
    if (none) none.hidden = shown > 0;
  });
}

const rulesForm = document.getElementById('rules-form');
if (rulesForm) {
  const area = rulesForm.querySelector('textarea');
  const out = document.getElementById('rules-preview');
  let timer = null, seq = 0;
  const el = (tag, cls, text) => { const n = document.createElement(tag); if (cls) n.className = cls; if (text != null) n.textContent = text; return n; };
  const show = (d) => {
    out.replaceChildren();
    if (d.error) { out.appendChild(el('p', 'error', 'These rules don\u2019t read: ' + d.error)); return; }
    out.appendChild(el('p', 'small', d.private + ' of ' + d.total + ' files would never be public.'));
    if (d.rules.length) {
      const t = el('table', 'list small'); const b = t.createTBody();
      d.rules.forEach((r) => {
        const tr = b.insertRow();
        const c1 = tr.insertCell(); c1.appendChild(el('code', '', r.rule));
        const c2 = tr.insertCell(); c2.className = 'nowrap';
        c2.textContent = !r.valid ? 'not a rule' : (r.count === 0 ? 'matches nothing' : (r.negated ? 'makes ' + r.count + ' public again' : r.count + ' file(s)'));
        if (r.count === 0 || !r.valid) c2.classList.add('warn');
        const c3 = tr.insertCell(); c3.className = 'muted';
        c3.textContent = r.sample.join(', ') + (r.count > r.sample.length ? ', \u2026' : '');
      });
      out.appendChild(t);
    }
    if (d.changes.length) {
      out.appendChild(el('p', 'small', 'Compared with the saved rules:'));
      const ul = el('ul', 'paths small');
      d.changes.forEach((c) => {
        const li = el('li', c[0] === '+' ? 'private' : '');
        li.appendChild(el('code', '', c.slice(2)));
        li.appendChild(document.createTextNode(c[0] === '+' ? ' becomes private' : ' becomes public'));
        ul.appendChild(li);
      });
      out.appendChild(ul);
    }
  };
  const run = () => {
    const n = ++seq;
    const body = new URLSearchParams({ rules: area.value });
    fetch(rulesForm.dataset.preview, { method: 'POST', body, credentials: 'same-origin' })
      .then((r) => r.json()).then((d) => { if (n === seq) show(d); }).catch(() => {});
  };
  area.addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(run, 350); });
  run();
}
