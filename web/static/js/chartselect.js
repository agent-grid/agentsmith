// A time selection shared by the lanes of an SVG chart. Both directions
// include the buckets at the endpoints. The page owns navigation.
import { s } from './dom.js';
import { timeSlot } from './clock.js';

export function selectTime(svg, { left, top, width, height, start, end, step, edges, minSpan = 0, preview, reset, select }) {
  const span = end - start;
  // Explicit edges let a chart clip either end of clock-aligned buckets.
  const last = edges ? edges.length - 2 : Math.ceil(span / step) - 1;
  if (last < 1 || span < minSpan) return;
  const at = i => edges ? edges[i] : Math.min(end, start + i * step);
  const x = t => left + width * (t - start) / span;
  const index = dx => {
    const offset = (dx - left) * span / width;
    const i = edges ? edges.findLastIndex(t => t - start <= offset) : Math.floor(offset / step);
    return Math.max(0, Math.min(last, i));
  };
  // SVG user units, including when a narrow view scales the chart.
  const point = e => new DOMPoint(e.clientX, e.clientY).matrixTransform(svg.getScreenCTM().inverse());
  const band = s('rect', { class: 'chart-selection', y: top, height, width: 0, 'aria-hidden': 'true' });
  svg.appendChild(band);
  svg.classList.add('can-select');
  let drag, anchor, edge, bounds, events;

  function cancel() {
    if (!events) return;
    events.abort();
    events = null;
    const id = drag?.id;
    drag = anchor = edge = bounds = null;
    svg.removeAttribute('data-selecting');
    band.setAttribute('width', 0);
    if (id != null && svg.hasPointerCapture(id)) svg.releasePointerCapture(id);
    reset();
  }

  function startAt(i) {
    cancel();
    anchor = edge = i;
    events = new AbortController();
    for (const name of ['blur', 'resize', 'hashchange']) window.addEventListener(name, cancel, { signal: events.signal });
  }

  function extend(i) {
    edge = i;
    // A clipped last bucket can be shorter than a legal selection.
    // Show the same minimum interval that release or Enter will apply.
    const to = Math.max(start + minSpan, at(Math.max(anchor, edge) + 1));
    const from = Math.min(at(Math.min(anchor, edge)), to - minSpan);
    bounds = { from, to };
    svg.setAttribute('data-selecting', '');
    band.setAttribute('x', x(from));
    band.setAttribute('width', x(to) - x(from));
    preview((x(from) + x(to)) / 2, timeSlot(from, to));
  }

  function commit() {
    const range = bounds;
    // Keep keyboard focus for a second selection. A pointer release should
    // not reopen a tooltip for the old cursor index on the new chart.
    const pointer = !!drag;
    cancel();
    if (pointer && range) svg.blur();
    if (range) select(range);
  }

  svg.addEventListener('pointerdown', e => {
    if (!e.isPrimary || e.button !== 0 || svg.closest?.('main[aria-busy]')) return;
    const p = point(e);
    if (p.x < left || p.x > left + width || p.y < top || p.y > top + height) return;
    svg.focus({ preventScroll: true });
    startAt(index(p.x));
    drag = { id: e.pointerId, x: e.clientX, y: e.clientY };
    svg.setPointerCapture(drag.id);
    svg.showPoint(anchor);
  });
  function move(e) {
    if (!drag || e.pointerId !== drag.id) return;
    const dx = Math.abs(e.clientX - drag.x);
    if (!bounds && (dx < 5 || dx < Math.abs(e.clientY - drag.y))) return;
    const i = index(point(e).x);
    if (!bounds || i !== edge) extend(i);
  }
  svg.addEventListener('pointermove', move);
  svg.addEventListener('pointerup', e => {
    if (!drag || e.pointerId !== drag.id) return;
    move(e);
    const tap = !bounds, i = anchor;
    commit();
    if (tap) svg.showPoint(i);
  });
  for (const name of ['pointercancel', 'lostpointercapture']) {
    svg.addEventListener(name, e => { if (drag?.id === e.pointerId) cancel(); });
  }
  svg.addEventListener('blur', cancel);
  svg.addEventListener('keydown', e => {
    if (svg.closest?.('main[aria-busy]')) return;
    if (e.key === 'Escape' && events) cancel();
    else if (drag) return;
    else if (e.key === 'Enter' && bounds) commit();
    else if (e.shiftKey && ['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) {
      if (!bounds) startAt(svg.cursorIndex ?? last);
      const next = e.key === 'Home' ? 0 : e.key === 'End' ? last : edge + (e.key === 'ArrowLeft' ? -1 : 1);
      extend(Math.max(0, Math.min(last, next)));
    } else {
      if (bounds && !e.shiftKey && e.key !== 'Shift') cancel();
      return;
    }
    e.preventDefault();
  });
}
