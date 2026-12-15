package cloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const (
	historyUsage     = "agentsmith cloud history --file FILE --out NEW.html"
	historyMaxInput  = 32 << 20
	historyMaxOutput = 96 << 20
)

// history is an offline import. It needs neither a configured server nor a
// connection to Cloud, and it never opens a live store.
func history(args []string) error {
	fs := flag.NewFlagSet("agentsmith cloud history", flag.ContinueOnError)
	file := fs.String("file", "", "workspace export (JSON)")
	out := fs.String("out", "", "new offline history file (.html)")
	if err := cliutil.ParseOptions(fs, args, os.Stdout, os.Stderr, historyUsage); err != nil {
		return err
	}
	if *file == "" || !strings.EqualFold(filepath.Ext(*out), ".html") {
		return cliutil.Usagef("usage: %s", historyUsage)
	}

	data, err := readHistory(*file)
	if err != nil {
		return err
	}
	var snapshot historyExport
	if !decodeHistory(data, &snapshot) {
		return errors.New("invalid or unsupported history export (expected version 1)")
	}
	page := historyPage{limit: historyMaxOutput - 1} // WriteSecretFile appends a newline.
	if err := historyTemplate.Execute(&page, snapshot); err != nil {
		return errors.New("cannot render history within the 96 MiB page size limit")
	}
	// WriteSecretFile creates with O_EXCL and 0600 (a protected DACL
	// on Windows), syncs and cleans up an incomplete write.
	if err := cliutil.WriteSecretFile(*out, page.String()); err != nil {
		return errors.New("cannot save history: choose a new .html file in a writable private directory")
	}
	return nil
}

func readHistory(path string) ([]byte, error) {
	badFile := errors.New("cannot read history: choose a regular local export file")
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, badFile
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, badFile
	}
	tooLarge := errors.New("history export exceeds 32 MiB")
	if info.Size() > historyMaxInput {
		return nil, tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, historyMaxInput+1))
	if err != nil {
		return nil, badFile
	}
	if len(data) > historyMaxInput {
		return nil, tooLarge
	}
	return data, nil
}

// A short JSON row can expand considerably into HTML. Bound that too,
// before creating any output file.
type historyPage struct {
	text  strings.Builder
	limit int
}

func (p *historyPage) Write(b []byte) (int, error) {
	if len(b) > p.limit-p.text.Len() {
		return 0, io.ErrShortWrite
	}
	return p.text.Write(b)
}

func (p *historyPage) String() string { return p.text.String() }

func decodeHistory(data []byte, dst *historyExport) bool {
	if !utf8.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if !dst.fields().read(d) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF && dst.valid()
}

// The v1 exporter emits every field, including null measurements and
// empty arrays. Match names exactly once, in any order. Decoding into a
// struct directly would silently merge duplicates and accept case variants.
type historyRecord map[string]any

func (fields historyRecord) read(d *json.Decoder) bool {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[name] == nil {
			return false
		}
		dst := fields[name]
		delete(fields, name)
		switch target := dst.(type) {
		case historyRecord:
			if !target.read(d) {
				return false
			}
		case historyList:
			if !target(d) {
				return false
			}
		default:
			var raw json.RawMessage
			if d.Decode(&raw) != nil || len(raw) > 4096 {
				return false
			}
			if bytes.Equal(raw, []byte("null")) {
				switch target.(type) {
				case **float64, **bool, **int:
				default:
					return false
				}
			}
			if json.Unmarshal(raw, dst) != nil {
				return false
			}
		}
	}
	end, err := d.Token()
	return err == nil && end == json.Delim('}') && len(fields) == 0
}

type historyList func(*json.Decoder) bool

var historyNoRunners historyList = func(d *json.Decoder) bool {
	start, err := d.Token()
	if err != nil || start != json.Delim('[') {
		return false
	}
	end, err := d.Token()
	return err == nil && end == json.Delim(']')
}

// Append only complete records. A dense array of nulls or empty objects
// must not be able to allocate a large slice of zero-valued structs.
func historyRows[T any](rows *[]T, fields func(*T) historyRecord) historyList {
	return func(d *json.Decoder) bool {
		if tok, err := d.Token(); err != nil || tok != json.Delim('[') {
			return false
		}
		for d.More() {
			var row T
			if !fields(&row).read(d) {
				return false
			}
			*rows = append(*rows, row)
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	}
}
