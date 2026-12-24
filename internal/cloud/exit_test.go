package cloud

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const historyFixture = `{
 "version":1,"workspace":"Build & <script>alert(1)</script>","exported_at":1700000000,
 "fleet":{"devices":[
  {"id":"00000000000000000000000000000001","alias":"build-1","mode":"ci","os":"linux","arch":"amd64",
   "last_seen":1699999999,"online":true,"cpu_pct":0,"mem_pct":12.5,"disk_pct":null,
   "discovery":"known","busy":true,"runner_count":2,"busy_count":1,"runners":[],
   "samples":[{"at":1699999900,"cpu_pct":null,"mem_pct":100,"disk_pct":31.5},
              {"at":1699999999,"cpu_pct":0,"mem_pct":12.5,"disk_pct":null}]},
  {"id":"00000000000000000000000000000002","alias":"build-2","mode":"personal","os":"darwin","arch":"arm64",
   "last_seen":0,"online":false,"cpu_pct":null,"mem_pct":null,"disk_pct":null,
   "discovery":"unknown","busy":null,"runner_count":null,"busy_count":null,"runners":[],"samples":[]}
 ]},
 "github":{"connected":true,"stale":true,"last_sync":1699999000,"error":"rate_limited",
  "repos":[{"id":7,"name":"acme/web","enabled":true}],
  "jobs":[{"id":42,"repo":"acme/web","status":"completed","conclusion":"success","queued_at":1699999500,
   "started_at":1699999510,"completed_at":1699999520,"runner_id":17,"url":"https://example.com/job/42"},
   {"id":43,"repo":"acme/web","status":"queued","conclusion":"","queued_at":1699999600,
    "started_at":0,"completed_at":0,"runner_id":0,"url":"javascript:alert(2)"}]}
}`

const historyEmpty = `{"version":1,"workspace":"Lab","exported_at":1700000000,"fleet":{"devices":[]},
 "github":{"connected":false,"stale":false,"last_sync":0,"error":"","repos":[],"jobs":[]}}`

func historyFiles(t *testing.T, input string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS != "windows" {
		// TempDir's numbered child uses the process umask. Give the
		// fixture a private directory and a physical path on macOS.
		var err error
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil || os.Chmod(dir, 0700) != nil {
			t.Fatal("cannot prepare private fixture directory")
		}
	}
	src := filepath.Join(dir, "export.json")
	if err := os.WriteFile(src, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	return src, filepath.Join(dir, "history.html")
}

func TestHistoryOffline(t *testing.T) {
	src, out := historyFiles(t, historyFixture)
	if err := history([]string{"--out", out, "--file", src}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(out)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("expected a private HTML file")
	}
	// Also checks the protected DACL on Windows.
	page, err := cliutil.ReadSecretFile(out, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<title>AgentSmith Cloud · Offline history</title>",
		"default-src 'none'", "Build &amp; &lt;script&gt;alert(1)&lt;/script&gt;",
		"2023-11-14 22:13:20 UTC", "build-1", "CPU 0.0%", "Memory 12.5%", "Disk —",
		"Busy runners 1 of 2", "Metric samples (2)", "100.0%", "31.5%", "build-2",
		"No retained samples", "rate_limited", "acme/web", "success", "queued", "<td>17</td>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"<script", "<img", "javascript:", "https:", "href=", "src=", "url(", "1970-", "ZgotmplZ"} {
		if strings.Contains(page, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != historyFixture {
		t.Error("source changed")
	}
}

func TestHistoryProviderUnavailable(t *testing.T) {
	// During an outage the exporter can still return the fleet, but cannot
	// establish GitHub access. A false connected flag alone is ambiguous.
	fleet, _, _ := strings.Cut(historyFixture, `"github":`)
	input := fleet + `"github":{"connected":false,"stale":true,"last_sync":0,"error":"github_unavailable","repos":[],"jobs":[]}}`
	src, out := historyFiles(t, input)
	if err := history([]string{"--file", src, "--out", out}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	for _, want := range []string{"build-1", "GitHub unavailable at export", "github_unavailable"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"Disconnected at export", "No jobs", "0 jobs", "0 repositories"} {
		if strings.Contains(page, bad) {
			t.Errorf("unverified GitHub result reported as %q", bad)
		}
	}
}

func TestHistoryEmpty(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	if err := history([]string{"--file", src, "--out", out}); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(page), "No devices") || !strings.Contains(string(page), "No jobs") {
		t.Error("missing empty state")
	}
}

func TestHistoryOutputLimit(t *testing.T) {
	page := historyPage{limit: 1024}
	if err := historyTemplate.Execute(&page, historyExport{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("rendering did not stop at the page limit")
	}
	if len(page.String()) > page.limit {
		t.Fatal("page grew past the limit")
	}
}

func TestHistoryRejectsInvalid(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{`"version":1`, `"version":2`},
		{`"version":1`, `"version":1,"\u0076ersion":1`},
		{`"workspace"`, `"Workspace"`},
		{`"exported_at":1700000000`, `"exported_at":0`},
		{`"devices":[`, `"devices":[null,`},
		{`"alias":"build-1"`, `"alias":"<img>"`},
		{`"online":true`, `"online":null`},
		{`"cpu_pct":0`, `"cpu_pct":101`},
		{`"disk_pct":31.5`, `"disk_pct":-1`},
		{`"busy_count":1`, `"busy_count":3`},
		{`"runners":[]`, `"runners":[{}]`},
		{`"at":1699999999`, `"at":1699999900`},
		{`"samples":[]`, `"samples":null`},
		{`"connected":true,`, ``},
		{`"stale":true`, `"stale":true,"stale":false`},
		{`"repo":"acme/web"`, `"repo":"acme/other"`},
		{`"id":43`, `"id":42`},
		{`"runner_id":17`, `"runner_id":-1`},
		{`"url":`, `"private":"do-not-print","url":`},
		{`"url":`, `"url":null,"url":`},
		{"Build", "\xff"},
		{"Build", strings.Repeat("x", 4097)},
	} {
		data := strings.Replace(historyFixture, tc.from, tc.to, 1)
		if data == historyFixture || decodeHistory([]byte(data), new(historyExport)) {
			t.Errorf("failed rejection for %s", tc.from)
		}
	}
	for _, bad := range []string{"", "{}", "null", historyEmpty + " {}", historyEmpty + "!", historyEmpty[:len(historyEmpty)-1]} {
		if decodeHistory([]byte(bad), new(historyExport)) {
			t.Error("accepted malformed export")
		}
	}
}

func TestHistoryNoOverwrite(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	if err := os.WriteFile(out, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := history([]string{"--file", src, "--out", out}); err == nil {
		t.Fatal("overwrote existing file")
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "original" {
		t.Fatal("existing file changed")
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(filepath.Dir(out), "link.html")
	target := filepath.Join(filepath.Dir(out), "absent")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := history([]string{"--file", src, "--out", link}); err == nil {
		t.Fatal("followed output symlink")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created symlink target")
	}
	srcLink := filepath.Join(filepath.Dir(src), "link.json")
	if err := os.Symlink(src, srcLink); err != nil {
		t.Fatal(err)
	}
	if _, err := readHistory(srcLink); err == nil {
		t.Fatal("followed input symlink")
	}
}

func TestHistoryPrivatePublication(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	dir := filepath.Dir(out)
	t.Chdir(dir)
	if os.Link(src, out) != nil {
		t.Fatal("fixture hard link")
	}
	if history([]string{"--file", src, "--out", filepath.Base(out)}) == nil {
		t.Fatal("accepted existing hard link")
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != historyEmpty {
		t.Fatal("modified linked export")
	}
	if err := history([]string{"--file", src, "--out", "new.html"}); err != nil {
		t.Fatal("refused private relative output")
	}
	info, err := os.Lstat("new.html")
	if err != nil || !info.Mode().IsRegular() || !privateObject("new.html", info) ||
		(runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("expected one private report with a single link")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Fatal("unexpected files after publication")
	}
}

func TestHistoryRequiresNewHTML(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	if err := os.Rename(src, out); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{out, src} {
		if err := history([]string{"--file", out, "--out", dst}); err == nil {
			t.Error("expected a distinct new HTML file")
		}
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != historyEmpty {
		t.Error("changed input")
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Error("created non-HTML output")
	}
}

func TestHistoryFailureLeavesNoFile(t *testing.T) {
	src, out := historyFiles(t, historyEmpty+" do-not-print")
	for _, args := range [][]string{
		nil, {"--file", src}, {"--out", out}, {"--file", src, "--out", out},
		{"--file", src, "--out", out, "do-not-print"}, {"--file", filepath.Dir(src), "--out", out},
		{"--do-not-print", src, "--out", out},
	} {
		if err := history(args); err == nil || strings.Contains(err.Error(), "do-not-print") || strings.Contains(err.Error(), src) {
			t.Error("expected a safe error")
		}
	}
	if err := os.Truncate(src, historyMaxInput+1); err != nil {
		t.Fatal(err)
	}
	if err := history([]string{"--file", src, "--out", out}); err == nil || !strings.Contains(err.Error(), "32 MiB") {
		t.Fatal("missing size rejection")
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("left output after error")
	}
}
