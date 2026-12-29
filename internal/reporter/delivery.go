package reporter

import (
	"errors"
	"io"
	"os"
	"strconv"
)

const (
	deliveryFile = "delivery"
	pendingFile  = "delivery.next"
)

// The reporter lock serializes updates. No credentials or samples are stored.
// Only a successfully published bound can precede a network attempt. An
// interrupted staging file can therefore always be discarded on restart.
func (s *store) discardBound(name string) error {
	f, err := s.open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || f.Close() != nil || s.unlinkBound(name) != nil {
		return errState
	}
	return nil
}

func (s *store) deliveryBound() (int64, error) {
	if err := s.discardBound(pendingFile); err != nil {
		return 0, err
	}
	f, err := s.open(deliveryFile)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, errState
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 21))
	if err != nil {
		return 0, errState
	}
	stamp, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || stamp < 0 || strconv.FormatInt(stamp, 10) != string(b) {
		return 0, errInvalid
	}
	return stamp, nil
}

func (s *store) saveBound(stamp int64) error {
	f, err := s.create(pendingFile)
	if err != nil {
		return errState
	}
	if _, err = f.WriteString(strconv.FormatInt(stamp, 10)); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil || s.replaceBound() != nil {
		return errState
	}
	return nil
}
