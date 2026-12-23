// The header filters (SPEC §7.1): projects, runner labels and runner groups
// are this one control. A button opens a labelled group of checkboxes beside
// it; a tick applies at once and the menu stays open for more. The open menu
// is never rebuilt: ctx.openFilter holds it, and renderAround draws the page's
// new data around it.
import { h, clear } from './dom.js';
import { lucide } from './icons/lucide.js';

// filterPicker(ctx, props) → the control, or, while this filter's menu is
// open, a placeholder that renderAround swaps for the live one.
//
//   options, selected   keys; display(key) and detail(key) are their words
//   caption(keys)       the button's words for a selection
//   onApply(keys, { replace })  replace: not the first change since the menu
//                       opened, so Back returns to the filter from before it
export function filterPicker(ctx, props) {
  const { key } = props;
  if (ctx.openFilter?.key === key) {
    ctx.openFilter.update(props);
    return h('span', { hidden: true, 'data-filter-slot': key });
  }
  const { kind, itemName, icon, limit, searchAt, onApply, refocus, selectionLabel } = props;
  let p = props;
  let chosen = new Set(p.selected);
  let changed = false; // since the menu opened
  const show = item => (p.display ? p.display(item) : item);

  const id = `filter-${key}`;
  const lbl = h('span', { class: 'lbl' });
  const btn = h('button', {
    type: 'button', class: ['btn', 'proj-btn'], 'aria-expanded': 'false', 'aria-controls': id, 'data-key': `${key}:picker`,
  }, lucide(icon), lbl);
  const list = h('ul', { class: 'proj-list' });
  const empty = h('p', { class: 'small muted proj-note' });
  const note = h('p', { class: 'small muted proj-note' });
  const all = h('button', { type: 'button', class: 'btn small', 'data-key': `${key}:all` }, `Show all ${kind}s`);
  // Shown once there are many options, also when they come into an open menu.
  const find = h('input', { type: 'search', class: 'proj-search', placeholder: `Search ${itemName}`, 'aria-label': `Search ${itemName}`, autocomplete: 'off', hidden: true });
  // tabindex: a click on text in the menu keeps the focus, and so the keys, in it.
  const pop = h('div', { class: 'proj-pop', id, role: 'group', 'aria-label': `Filter by ${kind}`, tabindex: '-1', hidden: true },
    find, list, empty, note, h('div', { class: 'proj-actions' }, all));
  const wrap = h('div', { class: 'proj' }, btn, pop);

  const paintButton = () => {
    const keys = [...chosen];
    const caption = p.caption(keys);
    lbl.textContent = caption;
    btn.classList.toggle('set', keys.length > 0);
    if (keys.length) btn.setAttribute('aria-label', `${selectionLabel || caption}: ${keys.map(show).join(', ')}`);
    else btn.removeAttribute('aria-label');
  };

  // One row per option, kept for as long as the menu is open.
  const rows = new Map(), rowAt = new Map(); // by option, by its li
  const rowOf = item => {
    if (rows.has(item)) return rows.get(item);
    const box = h('input', { type: 'checkbox', value: item });
    const name = h('span', { class: 'proj-name' });
    const row = { li: h('li', null, h('label', { class: 'proj-tick' }, box, name)), box, name, words: null };
    box.addEventListener('change', () => {
      box.focus({ preventScroll: true }); // WebKit does not focus what is clicked
      const next = new Set(chosen);
      if (box.checked) next.add(item); else next.delete(item);
      apply(next);
    });
    rows.set(item, row);
    rowAt.set(row.li, row);
    return row;
  };

  // paint puts options, ticks and the note into the rows there are: a row that
  // has the focus, and the list's scroll offset, stay as they are.
  const paint = () => {
    if (p.options.length > searchAt) find.hidden = false;
    const term = find.value.trim().toLowerCase();
    const full = chosen.size >= limit;
    let at = list.firstChild, shown = 0;
    const offered = p.options.map(item => rowOf(item).li);
    const kept = new Set(offered);
    for (const li of offered) {
      // Passes over options no longer offered: they stay until the menu closes.
      while (at && !kept.has(at)) at = at.nextSibling;
      if (at === li) at = at.nextSibling; else list.insertBefore(li, at);
    }
    for (const [item, row] of rows) {
      const name = show(item), context = p.detail ? p.detail(item) || '' : '';
      const missing = (p.unreported || []).includes(item) ? ` (${p.missingText || 'unreported'})` : '';
      const words = `${name}\n${context}\n${missing}`;
      if (row.words !== words) {
        row.words = words;
        clear(row.name).append(name, ...[context && ` · ${context}`, missing].filter(Boolean).map(t => h('span', { class: 'muted small' }, t)));
        row.name.setAttribute('title', context ? `${name} (${context})` : name);
      }
      row.box.checked = chosen.has(item);
      row.box.disabled = full && !chosen.has(item);
      row.li.hidden = !`${name} ${context}`.toLowerCase().includes(term);
      if (!row.li.hidden) shown++;
    }
    empty.hidden = shown > 0;
    empty.textContent = shown ? '' : p.options.length ? `No matching ${itemName}.` : p.emptyText || `No ${itemName}.`;
    note.textContent = full ? `At most ${limit} ${kind}s.` : chosen.size ? `${chosen.size} selected` : `Showing all ${kind}s`;
  };

  const apply = next => {
    chosen = next;
    paintButton();
    paint();
    const replace = changed;
    changed = true;
    onApply([...chosen], { replace });
  };

  const onDoc = e => {
    if (wrap.contains(e.target)) return;
    close(false);
    // Back to the button, unless the click gave the focus to something else.
    setTimeout(() => {
      const a = document.activeElement;
      if (!a || a === document.body || pop.contains(a)) focusButton();
    }, 0);
  };
  // The page may have been drawn again since: then the button is a new one.
  const focusButton = () => {
    const now = btn.isConnected ? btn : ctx.main?.querySelector(`[data-key="${key}:picker"]`);
    now?.focus({ preventScroll: true });
  };
  const close = (focus = true) => {
    if (pop.hidden) return;
    pop.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    document.removeEventListener('click', onDoc, true);
    ctx.openFilter = null;
    if (focus) focusButton();
  };
  const open = () => {
    ctx.openFilter?.close(false);
    changed = false;
    find.value = '';
    find.hidden = true;
    rows.clear();
    rowAt.clear();
    clear(list);
    paint();
    pop.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    document.addEventListener('click', onDoc, true);
    ctx.openFilter = {
      key, node: wrap, close,
      update(next) {
        p = next;
        chosen = new Set(p.selected);
        paintButton();
        paint();
      },
    };
    (stops()[0] || all).focus();
  };

  // What the arrow keys walk through, top to bottom.
  const stops = () => [!find.hidden && find, ...[...list.children].filter(li => !li.hidden).map(li => rowAt.get(li).box).filter(box => !box.disabled), all].filter(Boolean);

  btn.addEventListener('click', () => (pop.hidden ? open() : close()));
  btn.addEventListener('keydown', e => {
    if (e.key === 'ArrowDown' && pop.hidden) { e.preventDefault(); open(); }
  });
  wrap.addEventListener('keydown', e => {
    if (pop.hidden || e.defaultPrevented) return;
    if (e.key === 'Escape') { e.preventDefault(); close(); return; }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    e.preventDefault();
    const to = stops();
    const i = to.indexOf(document.activeElement);
    const step = e.key === 'ArrowDown' ? 1 : -1;
    to[i < 0 ? (step > 0 ? 0 : to.length - 1) : (i + step + to.length) % to.length].focus();
  });
  // Tab past the end leaves the menu: it must not stay over the page.
  wrap.addEventListener('focusout', e => {
    if (e.relatedTarget && !wrap.contains(e.relatedTarget)) close(false);
  });
  find.addEventListener('input', paint);
  all.addEventListener('click', () => {
    all.focus({ preventScroll: true });
    if (chosen.size) apply(new Set());
  });

  paintButton();
  if (refocus) setTimeout(focusButton, 0);
  return wrap;
}

// filteredWords is what the live message says once a selection is applied.
export function filteredWords(kind, names) {
  if (!names.length) return `Showing all ${kind}s.`;
  return `Filtered by ${names.length === 1 ? `${kind} ${names[0]}` : `${names.length} ${kind}s`}.`;
}

let live = null;

// announce tells a screen reader, politely, that the page was filtered. The
// region is outside the page's content, which every load replaces. '' takes
// the old words away: they are not true of the next page.
export function announce(text) {
  if (!live && !text) return;
  if (!live) document.body.appendChild(live = h('div', { class: 'sr', role: 'status', 'aria-live': 'polite', 'data-scope': 'filter-live' }));
  live.textContent = text;
}

// renderAround empties main and renders into it. An open filter menu stays
// mounted: taking it out of the document, even for a moment, would lose its
// focus and its scroll offset. The new page header goes in around it.
export function renderAround(ctx, main, render) {
  const menu = ctx.openFilter;
  const head = menu && [...main.children].find(el => el.contains(menu.node));
  if (!head) {
    menu?.close(false);
    clear(main);
    render();
    return;
  }
  for (const el of [...main.childNodes]) if (el !== head) el.remove();
  render();
  const slot = main.querySelector('[data-filter-slot]');
  const next = [...main.children].find(el => el !== head && (slot ? el.contains(slot) : el.matches('.page-head')));
  if (slot && next) graft(head, next, menu.node, slot);
  next?.remove(); // without a place for the menu (an error page) the old header stays
}

// graft gives old the children of next, except the branch that holds keep,
// which stays where next has slot.
function graft(old, next, keep, slot) {
  const branch = [...old.childNodes].find(el => el.contains(keep));
  const kids = [...next.childNodes];
  const at = kids.findIndex(el => el.contains(slot));
  for (const el of [...old.childNodes]) if (el !== branch) el.remove();
  branch.before(...kids.slice(0, at));
  branch.after(...kids.slice(at + 1));
  if (branch !== keep) graft(branch, kids[at], keep, slot);
}
