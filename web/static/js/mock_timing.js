// ?mock=timing. Use one set of observed actions for the fleet and machine pages.
const boxes = ['box-1', 'box-3', 'box-4'];

function action(sent, start, seconds, outcome = 'measured') {
  const at = offset => new Date(sent + offset * 1000).toISOString();
  const retry = seconds >= 120 || outcome === 'failed';
  const r = { action: start ? 'start' : 'stop', source: 'scaler', at: at(-2), sent_at: at(0),
    tried_at: at(retry ? 62 : 0), tries: retry ? 2 : 1, outcome, slow: false };
  if (!start) r.due_at = at(-24);
  if (outcome === 'unknown') {
    r.attempt_at = r.sent_at;
    delete r.sent_at;
  }
  if (outcome !== 'unknown') r.vm_size = 'Standard_X4_v2';
  if (outcome !== 'measured') return r;
  r.duration_s = seconds;
  r.slow = seconds >= (start ? 120 : 60);
  r.azure_at = at(start ? seconds - 25 : seconds);
  if (start) Object.assign(r, { ready_at: at(seconds), matching_at: at(seconds + 4),
    first_job_at: at(seconds + 12), wait_s: seconds + 148 });
  return r;
}

const minute = 60000;
export function timingRows(now, name) {
  const box = boxes.indexOf(name);
  if (box < 0) return [];
  const rows = [];
  for (let i = 0; i < 9; i++) {
    const sent = now - (6 + box * 12 + i * 150) * minute;
    if (box === 2 && i === 0) {
      rows.push(action(now - 20000, true, null, 'pending'), action(sent - 30 * minute, false, 20));
      continue;
    }
    if (box === 0 && i === 1) {
      // A slow stop, a failed start, then another start after the one-hour hold.
      rows.push(action(sent, true, 135), action(sent - 80 * minute, true, null, 'failed'),
        action(sent - 110 * minute, false, 65));
      continue;
    }
    rows.push(box === 0 && i === 2 ? action(sent, true, null, 'unknown') : action(sent, true, [75, 90, 68][i % 3]));
    rows.push(action(sent - 30 * minute, false, [20, 18, 30][i % 3]));
    if (box === 1 && i === 0) rows.push(action(sent - 110 * minute, false, null, 'failed'));
  }
  return rows.map((r, i) => ({ ...r, id: (box + 1) * 100 - i }));
}

export function timingSummary(now, from, to, pctl) {
  const rows = boxes.flatMap(name => timingRows(now, name))
    .filter(r => Date.parse(r.sent_at || r.attempt_at) >= from && Date.parse(r.sent_at || r.attempt_at) < to);
  function summary(kind) {
    const group = rows.filter(r => r.action === kind);
    const times = group.filter(r => r.outcome === 'measured').map(r => r.duration_s);
    const count = outcome => group.filter(r => r.outcome === outcome).length;
    return { total: group.length, measured: times.length, failed: count('failed'), unknown: count('unknown'),
      pending: count('pending'), retried: group.filter(r => r.tries > 1).length, slow: group.filter(r => r.slow).length,
      ...(times.length && { p50_s: pctl(times, 50), p95_s: pctl(times, 95) }) };
  }
  return rows.length ? { machine_timing: { starts: summary('start'), stops: summary('stop') } } : {};
}
