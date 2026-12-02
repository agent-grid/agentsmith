package config

import "io/fs"

// FileOwner is the part of a file's metadata that the trust check reads.
type FileOwner struct {
	UID  uint32
	Mode fs.FileMode
	// ACLWrite names an ACL entry that lets an account other than the owner
	// (or root) write or change the file, such as "group:staff allow
	// add_file". Empty when there is none.
	ACLWrite string
}

// Trust decides whether this process may act on agent state at a path.
//
// The fields select the Unix UID and provide a test seam for its file walk.
type Trust struct {
	EUID     int
	Lstat    func(string) (FileOwner, error)
	Readlink func(string) (string, error)
}
