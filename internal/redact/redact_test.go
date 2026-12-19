package redact

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	cases := map[string]string{
		"join asj_TESTTOKENaaaaaaaa now":       "join asj_" + Mask + " now",
		"Bearer asa_TESTTOKEN0123456789":       "Bearer asa_" + Mask,
		"Bearer ask_testtoken0123456789":       "Bearer ask_" + Mask,
		"ghp_TESTTOKEN00000000000000":          "ghp_" + Mask,
		"gho_TESTTOKEN0000 ghs_TESTTOKEN0000":  "gho_" + Mask + " ghs_" + Mask,
		"ghu_TESTTOKEN0000,ghr_TESTTOKEN0000":  "ghu_" + Mask + ",ghr_" + Mask,
		"github_pat_TESTTOKEN_00000000000":     "github_pat_" + Mask,
		"x=asj_TESTTOKENbbbbbbbb&y=1":          "x=asj_" + Mask + "&y=1",
		"nothing to see here":                  "nothing to see here",
		"short asa_x stays":                    "short asa_x stays",
		"the ghx_TESTTOKEN0000 prefix is fine": "the ghx_TESTTOKEN0000 prefix is fine",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHandler(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewTextHandler(&buf, nil)))
	log = log.With("pre", "asa_TESTTOKENpre00000")
	log.WithGroup("g").Info("got asj_TESTTOKENmsg0000",
		"s", "ghp_TESTTOKENattr000",
		"err", errors.New("bad github_pat_TESTTOKEN_err000"),
		slog.Group("inner", "tok", "asa_TESTTOKENinner00"),
		"n", 3,
	)
	out := buf.String()
	for _, leak := range []string{"TESTTOKENpre", "TESTTOKENmsg", "TESTTOKENattr", "TESTTOKEN_err", "TESTTOKENinner"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %s in %q", leak, out)
		}
	}
	if !strings.Contains(out, "n=3") || !strings.Contains(out, Mask) {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestShortJoinCodeAndPath(t *testing.T) {
	in := "enroll asc_abcdefghijklmnop from GET /join/ABCDEFGHIJKLMNOP and /join/abcdefghijklmnop/ and /JOIN/QRSTUVWXYZ234567 and /Join/qrstuvwxyz765432"
	out := String(in)
	for _, code := range []string{"abcdefghijklmnop", "ABCDEFGHIJKLMNOP", "QRSTUVWXYZ234567", "qrstuvwxyz765432"} {
		if strings.Contains(out, code) {
			t.Fatalf("code %s left in %q", code, out)
		}
	}
	if strings.Contains(out, "unused") {
		t.Fatalf("code left in %q", out)
	}
	if !strings.Contains(out, "asc_"+Mask) || !strings.Contains(out, "/join/"+Mask) {
		t.Fatalf("masked %q", out)
	}
}

func TestTelegramBotToken(t *testing.T) {
	cases := map[string]string{
		`Get "https://api.telegram.org/bot000000000:TESTTELEGRAMTOKEN/getUpdates?offset=1": dial tcp`: `Get "https://api.telegram.org/bot` + Mask + `/getUpdates?offset=1": dial tcp`,
		"https://api.telegram.org/file/bot123456789:ABCdef_ghi-jkl012/file.txt":                       "https://api.telegram.org/file/bot" + Mask + "/file.txt",
		"bare token bot123456:TESTTOKEN_01-ab in log":                                                 "bare token bot" + Mask + " in log",
		"http://bot123:8080/healthz":                                                                  "http://bot123:8080/healthz",
		"robot123456:TESTTOKEN_01-ab stays":                                                           "robot123456:TESTTOKEN_01-ab stays",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}
