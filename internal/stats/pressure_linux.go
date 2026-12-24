package stats

import (
	"os"
	"strconv"
	"strings"
)

// readPressure reads the kernel's pressure stall information and its swap
// counters. A kernel without PSI has no /proc/pressure, or refuses to read it.
func readPressure() pressureReading {
	var r pressureReading
	r.cpuSome, _ = readPSI("cpu") // full means nothing for the whole machine
	r.memSome, r.memFull = readPSI("memory")
	r.ioSome, r.ioFull = readPSI("io")
	if data, err := os.ReadFile("/proc/vmstat"); err == nil {
		r.swapIn, r.swapOut = parseSwapPages(string(data), uint64(os.Getpagesize()))
	}
	return r
}

func readPSI(resource string) (some, full *uint64) {
	data, err := os.ReadFile("/proc/pressure/" + resource)
	if err != nil {
		return nil, nil
	}
	return parsePSI(string(data))
}

// parsePSI reads the total= of "some avg10=0.00 avg60=0.00 avg300=0.00 total=0"
// and of the same line with full.
func parsePSI(data string) (some, full *uint64) {
	for line := range strings.Lines(data) {
		kind, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		_, total, ok := strings.Cut(rest, "total=")
		if !ok {
			continue
		}
		v := parseCount(total)
		switch kind {
		case "some":
			some = v
		case "full":
			full = v
		}
	}
	return some, full
}

// parseSwapPages reads pswpin and pswpout of /proc/vmstat, in bytes.
func parseSwapPages(data string, page uint64) (in, out *uint64) {
	for line := range strings.Lines(data) {
		name, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "pswpin" && name != "pswpout" {
			continue
		}
		v := parseCount(rest)
		if v == nil {
			continue
		}
		*v *= page
		if name == "pswpin" {
			in = v
		} else {
			out = v
		}
	}
	return in, out
}

func parseCount(s string) *uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return nil
	}
	return &v
}
