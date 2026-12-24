package runner

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
)

var errPlist = errors.New("not a launchd property list this can read")

// parseLaunchdJob reads the few keys of a launchd job that name what it runs,
// from an XML or a binary property list. A list without a label is no job
// launchd would load; it gives an empty one.
func parseLaunchdJob(data []byte) (folderJob, error) {
	read := plistXML
	if bytes.HasPrefix(data, []byte("bplist")) {
		read = plistBinary
	}
	values, err := read(data)
	if err != nil {
		return folderJob{}, err
	}
	var job folderJob
	for key, list := range values {
		if key != "ProgramArguments" && len(list) != 1 {
			return folderJob{}, errPlist
		}
		switch key {
		case "Label":
			job.name = list[0]
		case "WorkingDirectory":
			job.add(list[0], true)
		default:
			for _, arg := range list {
				job.add(arg, false)
			}
		}
	}
	if job.name == "" {
		return folderJob{}, nil
	}
	if len(job.name) > 255 || strings.ContainsFunc(job.name, func(r rune) bool { return r < ' ' || r == '"' || r == '\\' }) {
		job.name = "" // can't be told from another line of launchctl's answer
	}
	return job, nil
}

// launchdJobKey: true for the array, false for the single strings.
var launchdJobKey = map[string]bool{"Label": false, "Program": false, "ProgramArguments": true, "WorkingDirectory": false}

func plistXML(data []byte) (map[string][]string, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	next := func() (*xml.StartElement, error) { // nil at an end tag
		for {
			token, err := d.Token()
			if errors.Is(err, io.EOF) {
				err = errPlist
			}
			if err != nil {
				return nil, err
			}
			switch t := token.(type) {
			case xml.StartElement:
				return &t, nil
			case xml.EndElement:
				return nil, nil
			}
		}
	}
	for _, want := range []string{"plist", "dict"} {
		if start, err := next(); err != nil {
			return nil, err
		} else if start == nil || start.Name.Local != want {
			return nil, errPlist
		}
	}
	out := map[string][]string{}
	for range maxJobDictKeys {
		start, err := next()
		if err != nil {
			return nil, err
		}
		if start == nil {
			return out, nil
		}
		var key string
		if start.Name.Local != "key" {
			return nil, errPlist
		}
		if err := d.DecodeElement(&key, start); err != nil {
			return nil, err
		}
		if start, err = next(); err != nil {
			return nil, err
		} else if start == nil {
			return nil, errPlist
		}
		array, wanted := launchdJobKey[key]
		if !wanted {
			if err := d.Skip(); err != nil {
				return nil, err
			}
			continue
		}
		if _, twice := out[key]; twice {
			return nil, errPlist
		}
		switch {
		case !array && start.Name.Local == "string":
			var value string
			if err := d.DecodeElement(&value, start); err != nil {
				return nil, err
			}
			out[key] = []string{value}
		case array && start.Name.Local == "array":
			var value struct {
				Items []struct {
					XMLName xml.Name
					Text    string `xml:",chardata"`
				} `xml:",any"`
			}
			if err := d.DecodeElement(&value, start); err != nil {
				return nil, err
			}
			if len(value.Items) > maxJobArgs {
				return nil, errPlist
			}
			out[key] = []string{}
			for _, item := range value.Items {
				if item.XMLName.Local != "string" {
					return nil, errPlist
				}
				out[key] = append(out[key], item.Text)
			}
		default:
			return nil, errPlist
		}
	}
	return nil, errPlist
}

// binaryPlist reads the "bplist00" format: objects, a table of their offsets,
// and a 32-byte trailer. Only the top dictionary's strings and string arrays
// are read, so nothing here recurses. Objects can be used any number of
// times, so a small file could give a great deal of text: left is how many
// bytes of text one file may still give.
type binaryPlist struct {
	data             []byte
	offSize, refSize int
	count, table     uint64
	left             *int
}

func plistBinary(data []byte) (map[string][]string, error) {
	if len(data) < 8+32 || !bytes.HasPrefix(data, []byte("bplist00")) {
		return nil, errPlist
	}
	trailer := data[len(data)-32:]
	left := maxJobFile
	b := binaryPlist{left: &left, data: data[:len(data)-32], offSize: int(trailer[6]), refSize: int(trailer[7]),
		count: binary.BigEndian.Uint64(trailer[8:]), table: binary.BigEndian.Uint64(trailer[24:])}
	size := uint64(len(b.data))
	if b.offSize < 1 || b.offSize > 8 || b.refSize < 1 || b.refSize > 8 || b.table > size || b.count > (size-b.table)/uint64(b.offSize) {
		return nil, errPlist
	}
	kind, n, body, ok := b.object(binary.BigEndian.Uint64(trailer[16:]))
	if !ok || kind != 0xD || n > maxJobDictKeys {
		return nil, errPlist
	}
	refs, ok := b.refs(body, 2*n)
	if !ok {
		return nil, errPlist
	}
	out := map[string][]string{}
	for i, ref := range refs[:n] {
		key, ok := b.text(ref)
		if !ok {
			return nil, errPlist
		}
		array, wanted := launchdJobKey[key]
		if !wanted {
			continue
		}
		if _, twice := out[key]; twice {
			return nil, errPlist
		}
		items := refs[n+i : n+i+1]
		if array {
			kind, count, body, ok := b.object(refs[n+i])
			if !ok || kind != 0xA || count > maxJobArgs {
				return nil, errPlist
			}
			if items, ok = b.refs(body, count); !ok {
				return nil, errPlist
			}
		}
		out[key] = []string{}
		for _, item := range items {
			value, ok := b.text(item)
			if !ok {
				return nil, errPlist
			}
			out[key] = append(out[key], value)
		}
	}
	return out, nil
}

// object is the kind of object ref, its element count and where its content
// starts. The count is at most the file's size.
func (b binaryPlist) object(ref uint64) (kind byte, count int, body []byte, ok bool) {
	if ref >= b.count {
		return 0, 0, nil, false
	}
	at := bigEndian(b.data[b.table+ref*uint64(b.offSize):][:b.offSize])
	if at < 8 || at >= b.table {
		return 0, 0, nil, false
	}
	marker, body := b.data[at], b.data[at+1:b.table]
	kind, count = marker>>4, int(marker&0xF)
	if count == 0xF && (kind == 0x5 || kind == 0x6 || kind == 0xA || kind == 0xD) {
		if len(body) == 0 || body[0]>>4 != 1 || body[0]&0xF > 3 {
			return 0, 0, nil, false
		}
		width := 1 << (body[0] & 0xF)
		if len(body) < 1+width {
			return 0, 0, nil, false
		}
		long := bigEndian(body[1 : 1+width])
		if long > uint64(len(b.data)) {
			return 0, 0, nil, false
		}
		count, body = int(long), body[1+width:]
	}
	return kind, count, body, true
}

func (b binaryPlist) refs(body []byte, n int) ([]uint64, bool) {
	if len(body) < n*b.refSize {
		return nil, false
	}
	out := make([]uint64, n)
	for i := range out {
		out[i] = bigEndian(body[i*b.refSize:][:b.refSize])
	}
	return out, true
}

func (b binaryPlist) text(ref uint64) (string, bool) {
	kind, n, body, ok := b.object(ref)
	if ok && (kind == 0x5 || kind == 0x6) {
		if *b.left -= n * int(kind-4); *b.left < 0 { // UTF-16 counts twice
			return "", false
		}
	}
	switch {
	case !ok:
	case kind == 0x5 && len(body) >= n:
		return string(body[:n]), true
	case kind == 0x6 && len(body) >= 2*n:
		units := make([]uint16, n)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(body[2*i:])
		}
		return string(utf16.Decode(units)), true
	}
	return "", false
}

func bigEndian(data []byte) (v uint64) {
	for _, c := range data {
		v = v<<8 | uint64(c)
	}
	return v
}
