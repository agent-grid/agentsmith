package reporter

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
)

var (
	codePattern  = regexp.MustCompile(`^[A-Z2-7]{12}$`)
	matchPattern = regexp.MustCompile(`^[0-9]{6}$`)
	errDeclined  = errors.New("pairing not confirmed locally")
)

func validSecret(s string) bool {
	if len(s) != 43 || strings.ContainsAny(s, "\r\n") {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32
}

func (c *cli) pair(ctx context.Context, s *store, cfg config) error {
	var seed [32]byte
	rand.Read(seed[:])
	proof := base64.RawURLEncoding.EncodeToString(seed[:])
	hash := sha256.Sum256([]byte(proof))
	request := api.ReportStart{Alias: cfg.Alias, Mode: cfg.Mode, OS: runtime.GOOS, Arch: runtime.GOARCH, ProofHash: hex.EncodeToString(hash[:])}
	var start api.ReportStartResponse
	if err := c.post(ctx, cfg.Origin, "start", "", request, &start); err != nil {
		return err
	}
	remaining := time.Unix(start.ExpiresAt, 0).Sub(c.now())
	if !codePattern.MatchString(start.Code) || !matchPattern.MatchString(start.Match) || remaining > 12*time.Minute {
		return errProtocol
	}
	if remaining <= 0 {
		return errExpired
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	if _, err := fmt.Fprintf(c.out, "Open %s yourself and add this device. Only approve if the alias, mode and digits match.\nAlias: %s (%s)\nPairing code: %s\nMatch: %s\n", cfg.Origin, cfg.Alias, cfg.Mode, start.Code, start.Match); err != nil {
		return errDeclined
	}
	approval, err := c.poll(ctx, cfg.Origin, proof, start)
	if err != nil {
		return err
	}
	// Workspace names are untrusted display data. Escape controls, bidi
	// marks, lookalikes and quotes, and show the immutable ID separately.
	_, err = fmt.Fprintf(c.out, "Workspace: %s\nWorkspace ID: %s\nVerify both in Cloud. Share resource percentages and %d selected runner(s) with this workspace? Type yes to confirm: ",
		strconv.QuoteToASCII(approval.Workspace), approval.WorkspaceID, len(cfg.Runners))
	if err != nil || !c.accept(ctx) {
		return errDeclined
	}
	if ctx.Err() != nil || c.now().Unix() >= start.ExpiresAt {
		return errExpired
	}
	var confirmed api.ReportConfirmResponse
	// Never replay a confirmation. A timeout might have consumed the ticket.
	err = c.post(ctx, cfg.Origin, "confirm", proof, api.ReportConfirm{Ticket: approval.Ticket}, &confirmed)
	if errors.Is(err, errDeviceLimit) || errors.Is(err, errAccountDenied) {
		return err
	}
	if err != nil || !idPattern.MatchString(confirmed.DeviceID) || !validSecret(confirmed.Token) {
		return errors.New("pairing confirmation uncertain; revoke any new device in Cloud before pairing again")
	}
	cfg.DeviceID = confirmed.DeviceID
	cfg.WorkspaceID = approval.WorkspaceID
	cfg.Token = confirmed.Token
	if err := s.save(cfg); err != nil {
		return errors.New("cannot save private reporter state; revoke the new device in Cloud before pairing again")
	}
	fmt.Fprintln(c.out, "Paired. Run agentsmith report run under this account to start reporting.")
	return nil
}

// The CLI exits on interrupt or expiry even if the user never answers.
func (c *cli) accept(ctx context.Context) bool {
	answer := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(io.LimitReader(c.in, 16)).ReadString('\n')
		answer <- err == nil && strings.TrimSpace(line) == "yes"
	}()
	select {
	case <-ctx.Done():
		return false
	case ok := <-answer:
		return ok
	}
}

func (c *cli) poll(ctx context.Context, origin, proof string, start api.ReportStartResponse) (api.ReportPollResponse, error) {
	var empty api.ReportPollResponse
	const interval = 3 * time.Second
	delay, base := interval, 2*interval
	for {
		if c.now().Add(delay).Unix() >= start.ExpiresAt {
			return empty, errExpired
		}
		if err := c.wait(ctx, delay); err != nil {
			return empty, errExpired
		}
		if c.now().Unix() >= start.ExpiresAt {
			return empty, errExpired
		}
		var reply api.ReportPollResponse
		err := c.post(ctx, origin, "poll", proof, api.ReportPoll{Code: start.Code}, &reply)
		if err != nil {
			var retry bool
			delay, retry = retryDelay(err, base)
			if !retry {
				return empty, err
			}
			base = min(maxDelay, 2*base)
			continue
		}
		switch reply.State {
		case "pending":
			if reply.Workspace != "" || reply.WorkspaceID != "" || reply.Ticket != "" {
				return empty, errProtocol
			}
			delay, base = interval, 2*interval
		case "approved":
			if strings.TrimSpace(reply.Workspace) == "" || len(reply.Workspace) > 512 ||
				redact.String(reply.Workspace) != reply.Workspace || secretLike.MatchString(reply.Workspace) ||
				!idPattern.MatchString(reply.WorkspaceID) || !validSecret(reply.Ticket) {
				return empty, errProtocol
			}
			return reply, nil
		case "denied":
			return empty, errors.New("pairing denied in Cloud")
		default:
			return empty, errProtocol
		}
	}
}
