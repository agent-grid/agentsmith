package provision

// Inherit-only ACEs grant no rights to the inspected object. Above the
// policy directory, creating siblings cannot replace an existing name.
func policyGrantOK(protected, trusted bool, flags uint8, mask uint32) bool {
	const writes = 0x530d0156 // generic write/all, security/owner, deletion and file mutation
	denied := uint32(writes)
	if !protected {
		denied &^= 6
	} // FILE_ADD_FILE | FILE_ADD_SUBDIRECTORY
	return trusted || flags&8 != 0 || mask&denied == 0
}
