package serverupdate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// A round runs as root. What belongs to another account is read and changed by
// a child: the updater's own copy of this program with the rights of that
// account, `agentsmith server update child`. It does one thing and ends.
//
// It gets one line of JSON on stdin and prints one on stdout, both with a
// limit, and it has a limit of time. Its stdin stays open while the round
// lives: when it closes, the child ends at once, so that no child works on
// after a round that was killed.

const (
	childArg    = "child"
	childFormat = 1
	maxRequest  = 1 << 20
	maxReply    = 4 << 20
	maxText     = 300 // of what a child says, in runes
	maxConfig   = 1 << 20
	maxGroups   = 16 // that macOS takes
)

// What a child does.
const (
	doData    = "data"    // a Request in the data folder
	doLook    = "look"    // ask the server at its own address
	doMachine = "machine" // the machine id in the agent's own file
)

type childRequest struct {
	Format  int     `json:"format"`
	UID     uint32  `json:"uid"` // who the child must be
	GID     uint32  `json:"gid"`
	Root    bool    `json:"root"` // that account is root, and its folder was checked
	Do      string  `json:"do"`
	Folder  string  `json:"folder"`
	Address string  `json:"address,omitempty"`
	Data    Request `json:"data,omitzero"`
}

type childReply struct {
	Format  int    `json:"format"`
	Error   string `json:"error,omitempty"`
	Data    Reply  `json:"data,omitzero"`
	Look    Look   `json:"look,omitzero"`
	Machine string `json:"machine,omitempty"`
}

// Account is whose rights a child gets.
type Account struct {
	UID, GID uint32
	Groups   []uint32
}

// LookupAccount finds an account and its groups. When these can't be read it
// has only its own: that is less, never more.
func LookupAccount(name string) (Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return Account{}, errors.New("the account can't be looked up")
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
	if err1 != nil || err2 != nil {
		return Account{}, errors.New("the account has no usable id")
	}
	ids, _ := u.GroupIds()
	return Account{UID: uint32(uid), GID: uint32(gid), Groups: groupList(uint32(gid), ids, runtime.GOOS)}, nil
}

func groupList(own uint32, ids []string, goos string) []uint32 {
	out := []uint32{own}
	for _, id := range ids {
		if g, err := strconv.ParseUint(id, 10, 32); err == nil && !slices.Contains(out, uint32(g)) {
			out = append(out, uint32(g))
		}
	}
	if goos == "darwin" {
		out = out[:min(len(out), maxGroups)]
	}
	return out
}

// Child starts children for one account.
type Child struct {
	Program string // the updater's own copy of this program
	Account Account
	Folder  string // the data folder, or the agent's home
	Trust   config.Trust
}

// Data is the data folder of the server.
func (c Child) Data() Data { return childData{c} }

// Server asks the server. The account chose the address, so the question goes
// out with its rights.
func (c Child) Server() Server { return childServer{c} }

// Machine is the id of this computer's own agent, "" when it has none yet.
func (c Child) Machine(ctx context.Context) (string, error) {
	out, err := c.call(ctx, 30*time.Second, childRequest{Do: doMachine})
	return out.Machine, err
}

type childData struct{ Child }

func (c childData) Do(ctx context.Context, q Request) (Reply, error) {
	out, err := c.call(ctx, limitOf(q), childRequest{Do: doData, Data: q})
	return out.Data, err
}

type childServer struct{ Child }

func (c childServer) Look(ctx context.Context, address string) (Look, error) {
	out, err := c.call(ctx, 45*time.Second, childRequest{Do: doLook, Address: address})
	return out.Look, err
}

// limitOf is how long a child may work.
func limitOf(q Request) time.Duration {
	switch q.Op {
	case OpCopy, OpReady, OpAside, OpSaved, OpBack, OpStageDist:
		return 10 * time.Minute
	case OpInspect:
		if q.Sound {
			return 10 * time.Minute
		}
		return time.Minute
	case OpTidy:
		return 2 * time.Minute
	}
	return 30 * time.Second
}

// command is a child that is ready to start.
func (c Child) command(ctx context.Context) (*exec.Cmd, error) {
	// Nobody but the round's own account may have been able to write to it.
	if err := c.Trust.CheckPath(c.Program); err != nil {
		return nil, fmt.Errorf("the updater's own program is not safe to run: %w", err)
	}
	if c.Account.UID == 0 {
		// The child is root too, so nobody else may be able to plant a link.
		if err := c.Trust.CheckPath(c.Folder); err != nil {
			return nil, fmt.Errorf("it belongs to root, so only root may be able to write there: %w", err)
		}
	}
	if err := platform.CloseOthersOnExec(); err != nil {
		return nil, errors.New("the open files of this process can't be listed")
	}
	cmd := exec.CommandContext(ctx, c.Program, "server", "update", childArg)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	if err := platform.NewSession(cmd); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		if err := platform.RunAsGroups(cmd, c.Account.UID, c.Account.GID, c.Account.Groups); err != nil {
			return nil, err
		}
	} else if int64(c.Account.UID) != int64(os.Geteuid()) {
		return nil, errors.New("only root can work for another account")
	}
	cmd.Cancel = func() error { return platform.SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd, nil
}

// call starts a child and waits until it has ended, whatever happens.
func (c Child) call(ctx context.Context, limit time.Duration, q childRequest) (out childReply, err error) {
	q.Format, q.UID, q.GID, q.Root, q.Folder = childFormat, c.Account.UID, c.Account.GID, c.Account.UID == 0, c.Folder
	line, err := json.Marshal(q)
	if err != nil {
		return out, err
	}
	if len(line) >= maxRequest {
		return out, errors.New("the request is too long")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd, err := c.command(ctx)
	if err != nil {
		return out, err
	}
	answer := &limited{left: maxReply, over: cancel}
	cmd.Stdout = answer
	stdin, err := cmd.StdinPipe() // closed by Wait
	if err != nil {
		return out, err
	}
	if err := cmd.Start(); err != nil {
		return out, errors.New("the child could not be started")
	}
	go stdin.Write(append(line, '\n')) // ends with the child at the latest
	err = cmd.Wait()
	switch {
	case answer.tooLong.Load():
		return out, errors.New("the answer is too long")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return out, fmt.Errorf("it took longer than it may (%s at most), and was stopped", limit)
	case ctx.Err() != nil:
		return out, errors.New("it was stopped")
	case errors.Is(err, exec.ErrWaitDelay):
		_ = platform.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
		return out, errors.New("the child left something running")
	case err != nil:
		return out, errors.New("the child ended without an answer")
	}
	if err := oneJSON(answer.got.Bytes(), &out); err != nil || out.Format != childFormat {
		return childReply{}, errors.New("the answer can't be read")
	}
	if out.Error != "" {
		return childReply{}, errors.New(plain(out.Error, maxText))
	}
	out.clean()
	return out, nil
}

// clean cuts every text to what can safely be written to a file, a log or a
// message. They are the word of the other account.
func (r *childReply) clean() {
	r.Machine, r.Look.Version = plain(r.Machine, maxText), plain(r.Look.Version, maxText)
	r.Data.Address = plain(r.Data.Address, 2048)
	f := &r.Data.Facts
	f.Power, f.Sound = plain(f.Power, maxText), plain(f.Sound, maxText)
	for i := range f.Agents {
		f.Agents[i].ID = plain(f.Agents[i].ID, maxText)
	}
}

func plain(s string, limit int) string {
	var b strings.Builder
	for _, c := range s {
		if limit--; limit < 0 {
			break
		}
		if !unicode.IsPrint(c) {
			c = '?'
		}
		b.WriteRune(c)
	}
	return b.String()
}

// oneJSON reads one value that has no unknown field and nothing after it.
func oneJSON(data []byte, to any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(to); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("there is more than one value")
	}
	return nil
}

// limited keeps what it gets, and calls over when that is too much. The buffer
// is not embedded: io.Copy would use its ReadFrom, which has no limit.
type limited struct {
	got     bytes.Buffer
	left    int
	tooLong atomic.Bool
	over    func()
}

func (l *limited) Write(p []byte) (int, error) {
	if l.left -= len(p); l.left < 0 {
		l.tooLong.Store(true)
		l.over()
		return 0, errors.New("too long")
	}
	return l.got.Write(p)
}

// childMain is the child.
func childMain(in io.Reader, out io.Writer) error {
	platform.Umask(0077)
	r := bufio.NewReader(in)
	q, err := readRequest(r)
	if err != nil {
		return err
	}
	go func() { // the round has ended, or says something that it must not
		_, _ = r.ReadByte()
		os.Exit(1)
	}()
	reply := childReply{Format: childFormat}
	if err := q.allowed(os.Getuid(), os.Geteuid(), os.Getgid(), platform.BecomesRoot); err != nil {
		reply.Error = err.Error()
	} else if err := q.work(context.Background(), &reply); err != nil {
		reply = childReply{Format: childFormat, Error: err.Error()}
	}
	return json.NewEncoder(out).Encode(reply)
}

func readRequest(r *bufio.Reader) (q childRequest, err error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if line = append(line, part...); len(line) > maxRequest {
			return q, errors.New("the request is too long")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return q, errors.New("the request is not whole")
		}
	}
	if err := oneJSON(line, &q); err != nil || q.Format != childFormat {
		return q, errors.New("the request can't be read")
	}
	return q, nil
}

// allowed refuses to work with other rights than the round meant.
func (q childRequest) allowed(uid, euid, gid int, becomesRoot func() bool) error {
	switch {
	case uid != euid || int64(uid) != int64(q.UID) || int64(gid) != int64(q.GID):
		return errors.New("the child does not have the rights of the account that it works for")
	case uid == 0 && !q.Root:
		return errors.New("the child is root, and was not told that the account is")
	case uid != 0 && becomesRoot():
		return errors.New("the child could become root again")
	}
	return nil
}

func (q childRequest) work(ctx context.Context, out *childReply) (err error) {
	switch q.Do {
	case doData:
		out.Data, err = LocalData{Dir: q.Folder}.Do(ctx, q.Data)
	case doLook:
		out.Look, err = HTTPServer(nil).Look(ctx, q.Address)
	case doMachine:
		out.Machine, err = machineID(filepath.Join(q.Folder, "agent.json"))
	default:
		err = errors.New("unknown work")
	}
	return err
}

// machineID reads nothing else of the agent's file, which also has its token.
func machineID(path string) (string, error) {
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errors.New("agent.json can't be opened safely")
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("agent.json is not a regular file")
	}
	data, err := readLimited(f, maxConfig)
	var cfg struct {
		MachineID string `json:"machine_id"`
	}
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return "", errors.New("agent.json can't be read")
	}
	return cfg.MachineID, nil
}
