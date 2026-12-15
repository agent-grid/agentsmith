package runner

import (
	"archive/zip"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// The handle shares reads only: while it is open the archive cannot be
// written, renamed or deleted, and a file someone is writing cannot be opened.
func TestOpenRunnerZIPSharesReadsOnly(t *testing.T) {
	archive, _ := makeZIP(t, zipFiles("config.cmd"))
	held, err := openRunnerZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if writer, err := os.OpenFile(archive, os.O_WRONLY, 0); err == nil {
		writer.Close()
		t.Fatal("the archive was opened for writing while held")
	}
	if os.Rename(archive, archive+".moved") == nil || os.Remove(archive) == nil {
		t.Fatal("the archive was renamed or deleted while held")
	}
	if reader, err := os.Open(archive); err != nil {
		t.Fatalf("a reader was refused: %v", err)
	} else {
		reader.Close()
	}
	held.Close()

	writer, err := os.OpenFile(archive, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if file, err := openRunnerZIP(archive); err == nil {
		file.Close()
		t.Fatal("opened an archive that a writer holds")
	}
	if file, err := openRunnerZIP(filepath.Dir(archive)); err == nil {
		file.Close()
		t.Fatal("opened a directory as an archive")
	}
}

// Extracts a real actions/runner release when the caller names one:
// AGENTSMITH_TEST_RUNNER_ZIP is the downloaded file and
// AGENTSMITH_TEST_RUNNER_ZIP_SHA256 the digest its release publishes.
func TestRunnerZIPRealRelease(t *testing.T) {
	archive, sum := os.Getenv("AGENTSMITH_TEST_RUNNER_ZIP"), os.Getenv("AGENTSMITH_TEST_RUNNER_ZIP_SHA256")
	if archive == "" {
		t.Skip("AGENTSMITH_TEST_RUNNER_ZIP is not set")
	}
	digest, err := hex.DecodeString(sum)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "staging")
	if err := extractZIP(t, archive, digest, destination); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.cmd", "run.cmd", `bin\Runner.Listener.exe`} {
		if info, err := os.Stat(filepath.Join(destination, name)); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatalf("%s is missing or empty: %v", name, err)
		}
	}
	reader, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	t.Logf("archive entries: %d", len(reader.File))
	if err := os.RemoveAll(destination); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("the extracted tree was not removed: %v", err)
	}
	t.Log("extracted tree removed")
}
