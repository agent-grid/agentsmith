import { h } from './dom.js';
import { lucide } from './icons/lucide.js';
import { MAX, SEARCH_AT, search } from './projectstate.js';

// Both header filters use the same draft, keyboard and apply behavior.
export function filterPicker(ctx, { key, kind, itemName, icon, options, selected, caption, onApply, refocus }) {
  const draft = new Set(selected);
  const btn = h('button', {
    type: 'button', class: ['btn', 'proj-btn', selected.length ? 'set' : null],
    'aria-haspopup': 'dialog', 'aria-expanded': 'false', 'data-key': `${key}:picker`,
    title: selected.length ? selected.join(', ') : null,
  }, lucide(icon), h('span', { class: 'lbl' }, caption));
  const pop = h('div', { class: 'proj-pop', role: 'dialog', 'aria-label': `Filter by ${kind}`, hidden: true });
  const wrap = h('div', { class: 'proj' }, btn, pop);

  const list = h('ul', { class: 'proj-list' });
  const note = h('p', { class: 'small muted proj-note', role: 'status' });
  const all = h('button', { type: 'button', class: 'btn small', 'data-key': `${key}:all` }, `Show all ${kind}s`);
  const apply = h('button', { type: 'button', class: 'btn primary small', 'data-key': `${key}:apply` }, 'Apply');
  const cancel = h('button', { type: 'button', class: 'btn ghost small' }, 'Cancel');
  const find = options.length > SEARCH_AT
    ? h('input', { type: 'search', class: 'proj-search', placeholder: `Search ${itemName}`, 'aria-label': `Search ${itemName}`, autocomplete: 'off' })
    : null;

  const paint = () => {
    const shown = search(options, find ? find.value : '');
    const full = draft.size >= MAX;
    list.replaceChildren(...shown.map(r => {
      const box = h('input', { type: 'checkbox', value: r, checked: draft.has(r), disabled: full && !draft.has(r), 'aria-label': `Select ${r}` });
      box.addEventListener('change', () => {
        if (box.checked) draft.add(r); else draft.delete(r);
        paint();
        const again = list.querySelector(`input[value="${CSS.escape(r)}"]`);
        if (again) again.focus();
      });
      // The checkbox batches for Apply; the name applies this repo alone.
      const only = h('button', { type: 'button', class: 'proj-only mono', title: `Show only ${r}`, 'data-key': `${key}:only:${r}` }, r);
      only.addEventListener('click', () => { close(false); onApply([r]); });
      return h('li', null, h('label', { class: 'proj-tick' }, box), only);
    }));
    if (!shown.length) list.appendChild(h('li', { class: 'muted small' }, `No matching ${itemName}.`));
    note.textContent = full ? `At most ${MAX} ${kind}s.` : draft.size ? `${draft.size} selected` : `Showing all ${kind}s`;
  };

  const applyDraft = () => { const v = [...draft]; close(false); onApply(v); };
  let onDoc = null;
  const close = (focus = true) => {
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    document.removeEventListener('mousedown', onDoc, true);
    ctx.closeHeaderFilter = null;
    ctx.paused = false;
    if (focus) btn.focus();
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
    document.addEventListener('mousedown', onDoc, true);
    (find || list.querySelector('input') || apply).focus();
  };

  btn.addEventListener('click', () => (pop.hidden ? open() : close()));
  pop.addEventListener('keydown', e => {
    if (e.key === 'Escape') { e.preventDefault(); close(); return; }
    // Enter applies the draft, except on a button, which does its own thing.
    if (e.key === 'Enter' && !(e.target && e.target.tagName === 'BUTTON')) { e.preventDefault(); applyDraft(); }
  });
  if (find) find.addEventListener('input', paint);
  all.addEventListener('click', () => { close(false); onApply([]); });
  cancel.addEventListener('click', () => close());
  apply.addEventListener('click', () => applyDraft());

  pop.append(...[find, list, note].filter(Boolean), h('div', { class: 'proj-actions' }, all, h('span', { class: 'spacer' }), cancel, apply));
  if (refocus) {
    setTimeout(() => { if (btn.isConnected !== false) btn.focus(); }, 0);
  }
  return wrap;
}
