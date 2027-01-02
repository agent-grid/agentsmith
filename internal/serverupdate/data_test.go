//go:build !windows

package serverupdate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testRound = "0123456789abcdef"

// The server's account plants a link at every place where an operation goes.
// None is followed: the operation refuses, and what the link leads to is
// neither read, changed nor removed.
func TestPlantedLinks(t *testing.T) {
	type try struct {
		op    string
		at    string // the link, in the data folder
		to    string // "file", "database" or "folder"
		ready func(t *testing.T, w *world)
		ok    bool // it does not refuse, because it acts on the name alone
	}
	do := func(t *testing.T, w *world, r Request) Reply {
		t.Helper()
		r.Round = testRound
		out, err := LocalData{Dir: w.data}.Do(t.Context(), r)
		if err != nil {
			t.Fatalf("%s: %v", r.Op, err)
		}
		return out
	}
	copied := func(t *testing.T, w *world) { do(t, w, Request{Op: OpCopy}) }
	staged := func(t *testing.T, w *world) { do(t, w, stageRequest(t, w)) }
	swapped := func(t *testing.T, w *world) { staged(t, w); do(t, w, Request{Op: OpDistIn}) }
	var file FileID
	ready := func(t *testing.T, w *world) { copied(t, w); file = do(t, w, Request{Op: OpReady}).File }

	saved := func(t *testing.T, w *world) { ready(t, w); do(t, w, Request{Op: OpAside, File: file}) }

	tries := []try{
		{OpSpace, databaseName, "database", nil, false},
		{OpSpace, databaseName + "-wal", "file", nil, false},
		{OpAddress, "server.json", "file", nil, false},
		{OpInspect, databaseName, "database", nil, false},
		{OpInspect, databaseName + "-wal", "file", nil, false},
		{OpInspect, databaseName + "-shm", "file", nil, false},
		{OpCopy, databaseName, "database", nil, false},
		{OpCopy, workName, "folder", nil, false},
		{OpCopy, workName + "/copies", "folder", func(t *testing.T, w *world) { copied(t, w) }, false},
		{OpCopy, workName + "/copies/" + testRound + ".db", "database", copied, false},
		{OpDropCopy, workName + "/copies", "folder", copied, false},
		{OpDropCopy, workName + "/copies/" + testRound + ".db", "database", copied, true},
		{OpStageDist, distName, "folder", nil, false},
		{OpStageDist, workName, "folder", nil, false},
		{OpStageDist, workName + "/dist-new-" + testRound, "folder", staged, true}, // removed as a name, then made new
		{OpDistIn, distName, "folder", staged, false},
		{OpDistIn, workName + "/dist-new-" + testRound, "folder", staged, false},
		{OpDistIn, workName + "/dist-old-" + testRound, "folder", staged, false},
		{OpDistBack, distName, "folder", swapped, false},
		{OpDistBack, workName + "/dist-old-" + testRound, "folder", swapped, false},
		{OpReady, workName + "/copies", "folder", copied, false},
		{OpReady, workName + "/copies/" + testRound + ".db", "database", copied, false},
		{OpReady, workName + "/restore-" + testRound + ".db", "database", ready, true}, // removed as a name, then made new
		{OpAside, databaseName, "database", ready, false},
		{OpAside, databaseName + "-wal", "file", ready, false},
		{OpAside, databaseName + "-journal", "file", ready, false},
		{OpAside, workName + "/aside", "folder", ready, false},
		{OpAside, workName + "/aside/next-" + testRound, "folder", func(t *testing.T, w *world) {
			ready(t, w)
			os.Mkdir(filepath.Join(w.data, workName, "aside"), 0700)
		}, true}, // removed as a name, then made new
		{OpAside, workName + "/aside/" + testRound, "folder", func(t *testing.T, w *world) {
			ready(t, w)
			os.Mkdir(filepath.Join(w.data, workName, "aside"), 0700)
		}, false},
		{OpBack, databaseName, "database", saved, false},
		{OpBack, workName + "/restore-" + testRound + ".db", "database", saved, false},
		{OpBack, workName + "/aside", "folder", saved, false},
		{OpBack, workName + "/aside/" + testRound, "folder", saved, false},
		{OpBack, databaseName + "-wal", "file", saved, false},
		{OpTidy, workName + "/copies", "folder", copied, false},
		{OpTidy, workName + "/dist-new-" + testRound, "folder", staged, true},
		{OpTidy, workName + "/restore-" + testRound + ".db", "database", ready, true},
	}
	// The data folder itself, for every operation.
	all := []string{OpHold, OpSpace, OpAddress, OpInspect, OpCopy, OpDropCopy, OpStageDist, OpDistIn, OpDistBack, OpReady, OpAside, OpBack, OpTidy}
	tested := map[string]bool{OpHold: true} // a link there is a hold, below
	for _, op := range all {
		tries = append(tries, try{op: op, at: ".", to: "folder"})
	}
	for _, c := range tries {
		if c.at != "." {
			tested[c.op] = true
		}
		t.Run(c.op+" "+strings.ReplaceAll(c.at, "/", "_"), func(t *testing.T) {
			w := newWorld(t)
			w.Stop(t.Context())
			os.Remove(filepath.Join(w.data, databaseName+"-wal"))
			os.Remove(filepath.Join(w.data, databaseName+"-shm"))
			if c.ready != nil {
				c.ready(t, w)
			}
			// What the link leads to.
			out := filepath.Join(filepath.Dir(w.data), "victim")
			os.Mkdir(out, 0700)
			for n, data := range template.files {
				w.write(filepath.Join(out, n), data, 0600)
			}
			w.write(filepath.Join(out, testRound+".db"), template.files[databaseName], 0600)
			w.write(filepath.Join(out, "checksums.txt"), []byte("keep\n"), 0600)
			w.write(filepath.Join(out, "server.json"), []byte(`{"public_url":"http://127.0.0.1:1"}`), 0600)
			before := tree(t, out)
			target := map[string]string{"file": filepath.Join(out, "server.json"), "database": filepath.Join(out, databaseName), "folder": out}[c.to]
			link := filepath.Join(w.data, c.at)
			r := Request{Op: c.op, Round: testRound, HadDist: true, File: file}
			if c.op == OpStageDist {
				r = stageRequest(t, w)
			}
			if err := os.Rename(link, filepath.Join(filepath.Dir(w.folder), "moved")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			got, err := LocalData{Dir: w.data}.Do(t.Context(), r)
			if (err == nil) != c.ok {
				t.Errorf("answer %+v, %v", got, err)
			}
			if after := tree(t, out); after != before {
				t.Errorf("behind the link:\n%s\nwas\n%s", after, before)
			}
		})
	}
	for _, op := range all {
		if !tested[op] {
			t.Errorf("no link was planted for %s", op)
		}
	}
	t.Run("hold", func(t *testing.T) {
		w := newWorld(t)
		os.Symlink("/nowhere", filepath.Join(w.data, HoldFile))
		if r, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpHold}); err != nil || !r.Hold {
			t.Errorf("%+v %v", r, err)
		}
	})
}

// A link among the files that are staged, or a file that changed.
func TestStageDistRefusesItsSource(t *testing.T) {
	w := newWorld(t)
	r := stageRequest(t, w)
	from := filepath.Join(r.From, "install.sh")
	os.Rename(from, from+".real")
	os.Symlink(from+".real", from)
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), r); err == nil {
		t.Error("a link was followed")
	}
	os.Remove(from)
	w.write(from, []byte("other"), 0644)
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), r); err == nil {
		t.Error("another file was taken")
	}
	for _, name := range []string{"../x", "a/b", ".", ".."} {
		r := stageRequest(t, w)
		r.Files[name] = strings.Repeat("a", 64)
		if _, err := (LocalData{Dir: w.data}).Do(t.Context(), r); err == nil {
			t.Errorf("%q was taken", name)
		}
	}
	for _, round := range []string{"", "..", "../../../../x", strings.Repeat("g", 16)} {
		if _, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpTidy, Round: round}); err == nil {
			t.Errorf("round %q", round)
		}
	}
}

func stageRequest(t *testing.T, w *world) Request {
	t.Helper()
	r := Request{Op: OpStageDist, Round: testRound, From: filepath.Join(filepath.Dir(w.folder), "source"), Files: map[string]string{}}
	os.Mkdir(r.From, 0755)
	for _, n := range []string{"checksums.txt", "install.sh"} {
		w.write(filepath.Join(r.From, n), []byte(n), 0644)
		r.Files[n] = sumOf([]byte(n))
	}
	return r
}

// tree is every name, mode, link and content below dir.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		b.WriteString(path + " " + info.Mode().String())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b.WriteString(" " + sumOf(data))
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The -wal of a server that was killed never meets the restored file, and
// goes aside with its database.
func TestBackWithALeftWAL(t *testing.T) {
	w := newWorld(t)
	w.Stop(t.Context())
	do := func(r Request) Reply {
		t.Helper()
		r.Round = testRound
		out, err := LocalData{Dir: w.data}.Do(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	do(Request{Op: OpCopy})
	db := filepath.Join(w.data, databaseName)
	s, err := sqlOpen(db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetMaxOpenConns(1)
	w.exec(s, `PRAGMA journal_mode(WAL)`)
	w.exec(s, `PRAGMA wal_autocheckpoint(0)`)
	w.exec(s, `INSERT INTO settings(key,value_json,updated_at) VALUES('row9999','1',1)`)
	left := map[string][]byte{}
	for _, n := range []string{db, db + "-wal"} { // as they are while it runs
		if left[n], err = os.ReadFile(n); err != nil || len(left[n]) == 0 {
			t.Fatal(n, err)
		}
	}
	s.Close()
	for n, data := range left {
		w.write(n, data, 0600)
	}
	before := w.rowNames(filepath.Join(w.data, workName, "copies", testRound+".db"))
	file := do(Request{Op: OpReady}).File
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpBack, Round: testRound, File: file}); err == nil {
		t.Error("the newer database was replaced and not saved")
	}
	do(Request{Op: OpAside, File: file})
	do(Request{Op: OpBack, File: file})
	if got := w.rowNames(db); strings.Join(got, " ") != strings.Join(before, " ") {
		t.Errorf("rows %v, not %v", got, before)
	}
	aside := w.rowNames(filepath.Join(w.data, workName, "aside", testRound, databaseName))
	if len(aside) != len(before)+1 || aside[len(aside)-1] != "row9999" {
		t.Errorf("aside %v", aside)
	}
	// In use since: a second try changes nothing.
	w.addRows(1)
	now := w.rowNames(db)
	do(Request{Op: OpAside, File: file})
	do(Request{Op: OpBack, File: file})
	if got := w.rowNames(db); len(got) != len(now) {
		t.Errorf("new rows are lost: %v", got)
	}
	if _, err := (LocalData{Dir: w.data}).Do(t.Context(), Request{Op: OpBack, Round: testRound, File: FileID{1, 2}}); err == nil {
		t.Error("another file is taken for the restored one")
	}
}

// walWorld has a stopped server with a row that is only in the -wal, the old
// copy ready, and the newer database saved.
func walWorld(t *testing.T) (w *world, do func(LocalData, Request) (Reply, error), file FileID) {
	t.Helper()
	w = newWorld(t)
	w.Stop(t.Context())
	do = func(l LocalData, r Request) (Reply, error) {
		l.Dir, r.Round = w.data, testRound
		return l.Do(t.Context(), r)
	}
	for _, op := range []string{OpCopy, OpReady} {
		out, err := do(LocalData{}, Request{Op: op})
		if err != nil {
			t.Fatal(op, err)
		}
		file = out.File
	}
	w.leaveWAL()
	if out, err := do(LocalData{}, Request{Op: OpAside, File: file}); err != nil || !out.Saved {
		t.Fatal(out, err)
	}
	return w, do, file
}

func (w *world) asideHas(row string) bool {
	w.t.Helper()
	found, _ := filepath.Glob(filepath.Join(w.data, workName, "aside", "*", databaseName))
	for _, a := range found {
		w.intact(a)
		if slices.Contains(w.rowNames(a), row) {
			return true
		}
	}
	return false
}

// A database that can't be settled, and is not damaged, keeps its -wal.
func TestNotSettled(t *testing.T) {
	w, do, file := walWorld(t)
	db := filepath.Join(w.data, databaseName)
	if os.Geteuid() == 0 {
		t.Skip("root writes to every file")
	}
	os.Chmod(db, 0400)
	killed := LocalData{hook: func(s string) {
		if s == "data: removed -wal" {
			panic(killed{s})
		}
	}}
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("went on: %v", p)
			}
		}()
		if _, err := do(killed, Request{Op: OpBack, File: file}); err == nil {
			t.Error("no error")
		}
	}()
	if info, err := os.Stat(db + "-wal"); err != nil || info.Size() == 0 {
		t.Errorf("the -wal is gone: %v", err)
	}
	os.Chmod(db, 0600)
	os.Chmod(db+"-shm", 0600) // SQLite gives it the mode of the database
	for _, op := range []string{OpAside, OpBack} {
		if _, err := do(LocalData{}, Request{Op: op, File: file}); err != nil {
			t.Fatal(op, err)
		}
	}
	if !w.asideHas(w.walRow) {
		t.Error("the row of the -wal is lost")
	}
	w.intact(db)
}

// A copy that is whole is not replaced by one without the rows of the -wal, and
// the same copy is not made twice.
func TestAsideKeepsTheEarlier(t *testing.T) {
	w, do, file := walWorld(t)
	db := filepath.Join(w.data, databaseName)
	count := func() int {
		found, _ := filepath.Glob(filepath.Join(w.data, workName, "aside", "*"))
		return len(found)
	}
	aside := func() {
		t.Helper()
		if _, err := do(LocalData{}, Request{Op: OpAside, File: file}); err != nil {
			t.Fatal(err)
		}
	}
	if aside(); count() != 1 {
		t.Errorf("%d copies of the same", count())
	}
	os.Remove(db + "-wal")
	os.Remove(db + "-shm")
	w.addRows(1) // by a server that started without it
	later := w.lastRow()
	aside()
	if aside(); count() != 2 {
		t.Errorf("%d copies", count())
	}
	if _, err := do(LocalData{}, Request{Op: OpBack, File: file}); err != nil {
		t.Fatal(err)
	}
	if !w.asideHas(w.walRow) || !w.asideHas(later) {
		t.Errorf("-wal row %v, later row %v", w.asideHas(w.walRow), w.asideHas(later))
	}
}

// A damaged database does not stop the old one from going back.
func TestBackOverADamagedDatabase(t *testing.T) {
	w, do, file := walWorld(t)
	db := filepath.Join(w.data, databaseName)
	os.Remove(db + "-wal")
	w.write(db, []byte(strings.Repeat("no database ", 1000)), 0600)
	for _, op := range []string{OpAside, OpBack} {
		if _, err := do(LocalData{}, Request{Op: op, File: file}); err != nil {
			t.Fatal(op, err)
		}
	}
	w.intact(db)
}

// Somebody writes to the database while it is saved.
func TestAsideWhileItChanges(t *testing.T) {
	w, do, file := walWorld(t)
	w.write(filepath.Join(w.data, databaseName+"-wal"), nil, 0600)
	done := false
	_, err := do(LocalData{sync: func(f *os.File) error {
		if !done {
			done = true
			w.addRows(1)
		}
		return nil
	}}, Request{Op: OpAside, File: file})
	if err == nil || !strings.Contains(err.Error(), "changed while it was copied") {
		t.Errorf("%v", err)
	}
}
