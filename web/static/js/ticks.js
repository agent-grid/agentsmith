// rowSaver: one repo row of the GitHub repo picker, saved on every tick. No
// imports, so the rules run under Node in web/settings_ui_test.go.
//
//   const tick = rowSaver({ name, box, isWatched, send, show })
//   tick()  call on every change of box.checked
//
//   box        { checked } (the checkbox)
//   isWatched  name → bool: what the server has saved now
//   send       (name, want) → Promise: saves one repo change on the server
//   show       ({ kind: 'saving' | 'ok' | 'err', want, err }) paints the note
//
// Saves for one row run one at a time, and each sends the row's intent at
// the moment it starts (always: never skipped on what the cache says), so a
// quick on → off → on never lands out of order.
// Only the newest tick's completion updates the row; it sets the box to
// what the server has, so a failure rolls back to the saved state, never to
// a guess.
export function rowSaver({ name, box, isWatched, send, show }) {
  let seq = 0;
  let chain = Promise.resolve();
  return function tick() {
    const mine = ++seq;
    show({ kind: 'saving' });
    chain = chain.then(async () => {
      // Always send: the server merges and a repeat is a no-op, so a cache
      // that is behind (another tab, a reordered response) can never make
      // the row skip a save.
      const want = box.checked;
      await send(name, want);
      return want;
    }).then(want => {
      if (mine !== seq) return;
      box.checked = isWatched(name);
      show({ kind: 'ok', want });
    }, err => {
      if (mine !== seq) return;
      box.checked = isWatched(name);
      show({ kind: 'err', err });
    });
    return chain;
  };
}

// mergeWatch: the cached watch list after one repo tick's response. Only
// that repo's saved state is taken from the response (ticks on other rows
// may answer in any order, and an older response must not erase a newer
// save); the other cached repos stay as they are.
export function mergeWatch(cached, repo, response) {
  const key = repo.toLowerCase();
  const saved = (response || []).some(r => r.toLowerCase() === key);
  const rest = (cached || []).filter(r => r.toLowerCase() !== key);
  return saved ? [...rest, key] : rest;
}
