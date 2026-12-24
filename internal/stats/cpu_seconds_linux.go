package stats

import (
	"bytes"
	"errors"
	"io"
	"os"
)

// newCPUReader reads /proc/stat: one read gives the total, every core and the
// run queue. gopsutil would read it twice and has no run queue.
func newCPUReader() func(*cpuReading) error {
	var buf []byte
	return func(r *cpuReading) error {
		f, err := os.Open("/proc/stat")
		if err != nil {
			return err
		}
		defer f.Close()
		if buf == nil {
			buf = make([]byte, 16<<10)
		}
		n := 0
		for {
			got, err := f.Read(buf[n:])
			n += got
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if n == len(buf) {
				buf = append(buf, make([]byte, len(buf))...)
			}
		}
		return parseProcStat(buf[:n], r)
	}
}

func parseProcStat(data []byte, r *cpuReading) error {
	r.total, r.cores, r.waits, r.runnable = cpuTicks{}, r.cores[:0], true, -1
	found := false
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		name, rest, _ := bytes.Cut(line, []byte(" "))
		switch {
		case string(name) == "cpu":
			r.total, found = parseTicks(rest), true
		case bytes.HasPrefix(name, []byte("cpu")):
			r.cores = append(r.cores, parseTicks(rest))
		case string(name) == "procs_running":
			n, _ := nextNumber(rest)
			r.runnable = max(0, int(n)-1) // the reader itself runs now
		}
	}
	if !found {
		return errors.New("/proc/stat has no cpu line")
	}
	return nil
}

// parseTicks reads user nice system idle iowait irq softirq steal. The guest
// columns after them are already in user and nice.
func parseTicks(b []byte) cpuTicks {
	var v [8]float64
	for i := range v {
		v[i], b = nextNumber(b)
	}
	return cpuTicks{user: v[0] + v[1], system: v[2] + v[5] + v[6], idle: v[3], iowait: v[4], steal: v[7]}
}

// nextNumber reads b's first number, 0 without one, and returns the rest.
func nextNumber(b []byte) (float64, []byte) {
	b = bytes.TrimLeft(b, " ")
	var n uint64
	i := 0
	for ; i < len(b) && b[i] >= '0' && b[i] <= '9'; i++ {
		n = n*10 + uint64(b[i]-'0')
	}
	return float64(n), b[i:]
}
