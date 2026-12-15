package runner

import "errors"

// These are the mandatory label SID and the two policies required on the
// object itself. A process ID, even pinned, cannot authenticate a pipe handle.
const adminHighLabel = "S-1-16-12288"
const adminLabelPolicy uint32 = 3 // NO_WRITE_UP | NO_READ_UP

type adminPipeSecurity struct {
	owner, label string
	policy       uint32
}

func (s adminPipeSecurity) highReadWrite() bool {
	return s.label == adminHighLabel && s.policy == adminLabelPolicy
}

func checkCreatedAdminPipe(read func() (adminPipeSecurity, error)) error {
	s, err := read()
	if err != nil || !s.highReadWrite() {
		return errors.New("admin pipe mandatory label read-back failed")
	}
	return nil
}
