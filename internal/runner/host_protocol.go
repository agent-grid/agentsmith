package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"io"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

const hostMessageLimit = 64 << 10

type hostRequest struct {
	Op      string         `json:"op"`
	Name    string         `json:"name,omitempty"`
	Spec    api.RunnerSpec `json:"spec,omitempty"`
	Indexes []int          `json:"indexes,omitempty"`
	Token   string         `json:"token,omitempty"`
	Digest  string         `json:"digest,omitempty"`
	Record  wrapperPID     `json:"record,omitempty"`
}
type hostReply struct {
	Result  string            `json:"result"`
	Added   []api.AddedRunner `json:"added,omitempty"`
	Record  wrapperPID        `json:"record,omitempty"`
	Alive   bool              `json:"alive,omitempty"`
	Failing bool              `json:"failing,omitempty"`
}

func encodeHost(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil || len(data)+1 > hostMessageLimit {
		return nil, errors.New("runner host message exceeds limit")
	}
	return append(data, '\n'), nil
}
func decodeHost(data []byte, v any) error {
	if len(data) == 0 || len(data) > hostMessageLimit || data[len(data)-1] != '\n' || bytes.Count(data, []byte{'\n'}) != 1 {
		return errors.New("invalid runner host frame")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid runner host message")
	}
	return nil
}

func validateAdded(arch string, spec api.RunnerSpec, indexes []int, added []api.AddedRunner, complete bool) error {
	count := spec.Count
	if count == 0 {
		count = 1
	}
	bad := errors.New("invalid runner host registration report")
	if count < 1 || count > 8 || len(added) > count || (complete && len(added) != count) || (indexes != nil && !runnername.ValidIndexes(indexes, count)) {
		return bad
	}
	prefix, ok := runnername.Prefix("windows", arch)
	if !ok {
		return bad
	}
	seen := make(map[string]bool, len(added))
	for i, a := range added {
		if !runnername.Valid(a.Name) || !strings.HasPrefix(a.Name, prefix+"-") || seen[a.Name] || a.Repo != spec.Repo || !releaseVersion.MatchString(a.Version) || !slices.Equal(a.Labels, runnername.WithRole(spec.Labels)) {
			return bad
		}
		if indexes != nil && a.Name != runnername.Name(prefix, indexes[i]) {
			return bad
		}
		seen[a.Name] = true
	}
	return nil
}
