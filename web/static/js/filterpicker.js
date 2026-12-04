import { h } from './dom.js';
import { lucide } from './icons/lucide.js';

// Header filters share draft, keyboard and apply behavior.
export function filterPicker(ctx, {
  key, kind, itemName, icon, options, selected, caption, limit, searchAt, onApply, refocus,
  unreported = [], missingText = 'unreported', display = item => item, detail = () => '',
  selectionLabel = caption, emptyText = `No matching ${itemName}.`,
}) {
  const draft = new Set(selected);
  const btn = h('button', {
    type: 'button', class: ['btn', 'proj-btn', selected.length ? 'set' : null],
    'aria-haspopup': 'dialog', 'aria-expanded': 'false', 'data-key': `${key}:picker`,
    'aria-label': selected.length ? `${selectionLabel}: ${selected.map(display).join(', ')}` : null,
  }, lucide(icon), h('span', { class: 'lbl' }, caption));
  const pop = h('div', { class: 'proj-pop', role: 'dialog', 'aria-label': `Filter by ${kind}`, hidden: true });
  const wrap = h('div', { class: 'proj' }, btn, pop);

  const list = h('ul', { class: 'proj-list' });
  const note = h('p', { class: 'small muted proj-note', role: 'status' });
  const all = h('button', { type: 'button', class: 'btn small', 'data-key': `${key}:all` }, `Show all ${kind}s`);
  const apply = h('button', { type: 'button', class: 'btn primary small', 'data-key': `${key}:apply` }, 'Apply');
  const cancel = h('button', { type: 'button', class: 'btn ghost small' }, 'Cancel');
  const find = options.length > searchAt
    ? h('input', { type: 'search', class: 'proj-search', placeholder: `Search ${itemName}`, 'aria-label': `Search ${itemName}`, autocomplete: 'off' })
    : null;

  const paint = () => {
    const term = find ? find.value.trim().toLowerCase() : '';
    const shown = options.filter(item => `${display(item)} ${detail(item) || ''}`.toLowerCase().includes(term));
    const full = draft.size >= limit;
    list.replaceChildren(...shown.map(r => {
      const name = display(r);
      const context = detail(r);
      const box = h('input', { type: 'checkbox', value: r, checked: draft.has(r), disabled: full && !draft.has(r),
        'aria-label': `Select ${name}${context ? ` (${context})` : ''}` });
      box.addEventListener('change', () => {
        if (box.checked) draft.add(r); else draft.delete(r);
        paint();
        const again = list.querySelector(`input[value="${CSS.escape(r)}"]`);
        if (again) again.focus();
      });
      // The checkbox batches for Apply; the name applies this choice alone.
      const only = h('button', { type: 'button', class: 'proj-only mono', 'data-key': `${key}:only:${r}`, title: context ? `${name} (${context})` : null },
        name, context ? h('span', { class: 'muted small' }, ` · ${context}`) : null,
        unreported.includes(r) ? h('span', { class: 'muted small' }, ` (${missingText})`) : null);
      only.addEventListener('click', () => submit([r]));
      return h('li', null, h('label', { class: 'proj-tick' }, box), only);
    }));
    if (!shown.length) list.appendChild(h('li', { class: 'muted small' }, emptyText));
    note.textContent = full ? `At most ${limit} ${kind}s.` : draft.size ? `${draft.size} selected` : `Showing all ${kind}s`;
  };

  const submit = value => {
    close(false);
    onApply(value);
  };
  const applyDraft = () => submit([...draft]);
  let onDoc = null;
  const close = (focus = true) => {
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    document.removeEventListener('click', onDoc, true);
    ctx.closeHeaderFilter = null;
    ctx.paused = false;
    if (focus) btn.focus();
    setTimeout(() => ctx.flushRepaint?.(), 0);
  };
  const open = () => {
    ctx.closeHeaderFilter?.(false);
    ctx.closeHeaderFilter = close;
    draft.clear();
    selected.forEach(r => draft.add(r));
    if (find) find.value = '';
    paint();
    pop.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    ctx.paused = true;
    onDoc = e => { if (!wrap.contains(e.target)) close(false); };
    document.addEventListener('click', onDoc, true);
    (find || list.querySelector('input') || apply).focus();
  };

  btn.addEventListener('click', () => (pop.hidden ? open() : close()));
  pop.addEventListener('keydown', e => {
    if (e.key === 'Escape') { e.preventDefault(); close(); return; }
    // Enter applies the draft, except on a button, which does its own thing.
    if (e.key === 'Enter' && !(e.target && e.target.tagName === 'BUTTON')) { e.preventDefault(); applyDraft(); }
  });
  if (find) find.addEventListener('input', paint);
  all.addEventListener('click', () => submit([]));
  cancel.addEventListener('click', () => close());
  apply.addEventListener('click', () => applyDraft());

  pop.append(...[find, list, note].filter(Boolean), h('div', { class: 'proj-actions' }, all, h('span', { class: 'spacer' }), cancel, apply));
  if (refocus) {
    setTimeout(() => { if (btn.isConnected !== false) btn.focus(); }, 0);
  }
  return wrap;
}
