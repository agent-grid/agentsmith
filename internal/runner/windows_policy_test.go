package runner

import (
	"archive/zip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestWindowsRegistrationInputs(t *testing.T) {
	const token = "TESTTOKEN"
	args := configArgs("windows-x64-17", api.RunnerSpec{Repo: "acme/web", Labels: []string{"ci", "as-rule"}})
	got, err := windowsConfigArgs(args, "C:")
	if err != nil || !slices.Contains(got, `C:\asw\17`) {
		t.Fatalf("registration %v: %v", got, err)
	}
	for _, forbidden := range []string{token, "--token", "--no-default-labels", "--runasservice"} {
		if strings.Contains(strings.Join(got, " "), forbidden) {
			t.Fatal("unsafe registration arguments")
		}
	}
	for _, idx := range []int{2, 4, 6, 8} {
		for _, suffix := range []string{"&whoami", "%PATH%", "|", "!VAR!", "\n", "'"} {
			changed := slices.Clone(args)
			changed[idx] += suffix
			if _, err := windowsConfigArgs(changed, "C:"); err == nil {
				t.Fatal("accepted batch metacharacter")
			}
		}
	}
	if got, err := windowsConfigArgs([]string{"remove"}, "C:"); err != nil || !slices.Equal(got, []string{"remove"}) {
		t.Fatal("remove command")
	}
}
func TestRunnerAccountBoundary(t *testing.T) {
	if !isolatedAccount(false, false, true, 4096, 8192) {
		t.Fatal("separate low integrity account rejected")
	}
	for _, allow := range []bool{isolatedAccount(true, false, true, 4096, 8192), isolatedAccount(false, true, true, 4096, 8192), isolatedAccount(false, false, false, 4096, 8192), isolatedAccount(false, false, true, 8192, 8192), isolatedAccount(false, false, true, 12288, 8192)} {
		if allow {
			t.Fatal("unsafe runner token accepted")
		}
	}
	if (Scan{Incomplete: true}).CanManage() {
		t.Fatal("incomplete scan accepted")
	}
}
func TestWindowsZIPExtraction(t *testing.T) {
	for _, tc := range []struct {
		names      []string
		mode       os.FileMode
		attributes uint32
		ok         bool
	}{
		{[]string{"bin/Runner.Listener.exe"}, 0600, 0, true},
		{[]string{"../outside"}, 0600, 0, false}, {[]string{"bin/../x"}, 0600, 0, false},
		{[]string{"/absolute"}, 0600, 0, false}, {[]string{`C:\absolute`}, 0600, 0, false},
		{[]string{"bin/x:other"}, 0600, 0, false}, {[]string{"COM1.txt"}, 0600, 0, false},
		{[]string{"AUX "}, 0600, 0, false}, {[]string{"dir./test"}, 0600, 0, false},
		{[]string{"bin/A", "BIN/a"}, 0600, 0, false}, {[]string{"link"}, os.ModeSymlink | 0777, 0, false},
		{[]string{"junction"}, 0600, 0x400, false},
	} {
		t.Run(strings.Join(tc.names, "+"), func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "runner.zip")
			out, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			w := zip.NewWriter(out)
			for _, name := range tc.names {
				h := &zip.FileHeader{Name: name}
				h.SetMode(tc.mode)
				h.ExternalAttrs |= tc.attributes
				f, err := w.CreateHeader(h)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Write([]byte("data")); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if err := out.Close(); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			err = extractArchive(archive, root)
			if (err == nil) != tc.ok {
				t.Fatalf("extract returned %v", err)
			}
			if tc.ok {
				data, err := os.ReadFile(filepath.Join(root, tc.names[0]))
				if string(data) != "data" || err != nil {
					t.Fatal("missing extracted file")
				}
			}
		})
	}
}

func TestHostReportBoundToRequestedPlatformAndIndexes(t *testing.T) {
	spec := api.RunnerSpec{Repo: "acme/web", Count: 2}
	newRunner := func(name string) api.AddedRunner {
		return api.AddedRunner{Name: name, Repo: spec.Repo, Labels: []string{"ci"}, Version: "1.2.3"}
	}
	a, b := newRunner("windows-x64-2"), newRunner("windows-x64-3")
	for _, tc := range []struct {
		reply           []api.AddedRunner
		complete, valid bool
	}{
		{[]api.AddedRunner{a, b}, true, true}, {[]api.AddedRunner{a}, false, true},
		{[]api.AddedRunner{a}, true, false}, {[]api.AddedRunner{a, a}, true, false}, {[]api.AddedRunner{b, a}, true, false},
		{[]api.AddedRunner{newRunner("linux-x64-2"), b}, true, false},
	} {
		if (validateAdded("amd64", spec, []int{2, 3}, tc.reply, tc.complete) == nil) != tc.valid {
			t.Fatal("unexpected host report verdict")
		}
	}
}
func TestHostFramesRejectTrailingAndOversizedMessages(t *testing.T) {
	var r hostRequest
	valid := []byte("{\"op\":\"keep\",\"name\":\"windows-x64-1\"}\n")
	if err := decodeHost(valid, &r); err != nil {
		t.Fatal(err)
	}
	for _, frame := range [][]byte{append(slices.Clone(valid), valid...), []byte("{\"op\":\"add\",\"unknown\":true}\n"), []byte("{}{}\n"), make([]byte, hostMessageLimit+1)} {
		if decodeHost(frame, &r) == nil {
			t.Fatal("invalid frame accepted")
		}
	}
}

func TestWindowsZIPRefusesExcessiveDeclaredSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	if _, err := w.CreateRaw(&zip.FileHeader{Name: "bin/file", Method: zip.Store, UncompressedSize64: (2 << 30) + 1}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractZIP(path, t.TempDir()); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized ZIP: %v", err)
	}
}
