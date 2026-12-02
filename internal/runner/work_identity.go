package runner

import (
	"encoding/json"
	"errors"
	"io"
)

type workRootID struct {
	Volume uint32
	Index  uint64
}

func checkWorkIdentity(record io.Reader, current workRootID) error {
	data, err := io.ReadAll(io.LimitReader(record, 257))
	if err != nil {
		return err
	}
	var saved workRootID
	if len(data) > 256 || json.Unmarshal(data, &saved) != nil || saved.Index == 0 || saved != current {
		return errors.New("work directory differs from its recorded identity")
	}
	return nil
}
