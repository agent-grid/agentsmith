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
// the moment it starts, so a quick on → off → on never lands out of order.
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
      const want = box.checked;
      if (want !== isWatched(name)) await send(name, want);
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
