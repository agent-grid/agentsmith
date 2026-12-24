package stats

import "testing"

func TestParsePSI(t *testing.T) {
	some, full := parsePSI("some avg10=0.12 avg60=1.00 avg300=0.00 total=123456\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=789\n")
	if some == nil || *some != 123456 || full == nil || *full != 789 {
		t.Fatalf("%v %v", some, full)
	}
	some, full = parsePSI("some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n") // cpu on an older kernel
	if some == nil || *some != 0 || full != nil {
		t.Fatalf("%v %v", some, full)
	}
	for _, bad := range []string{"", "some avg10=0.00", "some total=x", "other total=5"} {
		if some, full := parsePSI(bad); some != nil || full != nil {
			t.Errorf("%q: %v %v", bad, some, full)
		}
	}
}

func TestParseSwapPages(t *testing.T) {
	in, out := parseSwapPages("pgpgin 9\npswpin 3\npswpout 5\npswpin_zero 7\n", 4096)
	if in == nil || *in != 3*4096 || out == nil || *out != 5*4096 {
		t.Fatalf("%v %v", in, out)
	}
	if in, out = parseSwapPages("nr_free_pages 1\npswpin x\n", 4096); in != nil || out != nil {
		t.Fatalf("%v %v", in, out)
	}
}
