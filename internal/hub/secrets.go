package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
	"github.com/lang315/sshgate/internal/sshx"
)

// SecretsRequest asks a human to type values for keys of an .env-style file
// (spec 2026-12-28). The AI never sees the values.
type SecretsRequest struct {
	Client, Server, Description string
	Path                        string // absolute, on the server
	Keys                        []string
}

var (
	ErrSecretsSu      = errors.New("request-secrets is not supported on this server")
	ErrSecretsExpired = errors.New("Approval timed out after 15 minutes; you may retry")
)

// Vars so tests can shorten them. secretsExpiry is longer than the broker's
// own: the human may have to fetch the keys first.
var (
	secretsExpiry       = 15 * time.Minute
	secretsWriteTimeout = 30 * time.Second
)

const maxSecretKeys = 20

var secretKeyName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func validateSecrets(r SecretsRequest) error {
	if err := config.ValidateDescription(r.Description); err != nil {
		return err
	}
	if err := validateAIPath(r.Path); err != nil {
		return err
	}
	if len(r.Keys) == 0 || len(r.Keys) > maxSecretKeys {
		return fmt.Errorf("give 1 to %d keys", maxSecretKeys)
	}
	for i, k := range r.Keys {
		if !secretKeyName.MatchString(k) {
			return errors.New("a key must be letters, digits and _, not start with a digit, and be at most 128 bytes")
		}
		if slices.Contains(r.Keys[:i], k) {
			return errors.New("a key is named twice")
		}
	}
	return nil
}

// validateAIPath checks a server path an approver will read.
func validateAIPath(path string) error {
	if len(path) > maxTransferPath {
		return errors.New("the path is too long")
	}
	if err := files.CheckAbs(path); err != nil {
		return err
	}
	// SanitizeCommand trims first, so a trailing newline or space shows only as a difference.
	if p, err := config.SanitizeCommand(path, -1); err != nil || p != path {
		return errors.New("the path contains a forbidden character or ends in a space")
	}
	return nil
}

// RequestSecrets waits for a human to type a value for each key, then writes
// them. No auto-allow grant answers it: it resolves under the strict lock
// rule and never calls autoStart. The values live only in the broker's
// decision and this call.
func (h *Hub) RequestSecrets(ctx context.Context, r SecretsRequest) (files.EnvResult, error) {
	var none files.EnvResult
	dc, err := h.resolveForAI(r.Server)
	if err != nil {
		var he *hiddenError
		if errors.As(err, &he) {
			fmt.Fprintf(os.Stderr, "hub: resolve %q: %v\n", r.Server, he.detail)
		}
		return none, err
	}
	if err := validateSecrets(r); err != nil {
		return none, err
	}
	if dc.SuPassword != "" { // SFTP runs as the login user, not root
		return none, ErrSecretsSu
	}
	red := redactorFor(dc)
	base := broker.FileRecord{Action: "secrets", Server: r.Server, Host: dc.Host, Port: dc.Port, Remote: []string{r.Path}, Keys: r.Keys,
		Client: r.Client, Description: red.Redact(r.Description)}
	fail := func(outcome, reason string, aiErr error) (files.EnvResult, error) {
		base.Outcome, base.Reason = outcome, red.Redact(reason)
		h.auditFile(base)
		if outcome == "error" {
			fmt.Fprintf(os.Stderr, "hub: secrets on %q: %s\n", r.Server, base.Reason)
		}
		return none, aiErr
	}

	ap, err := h.approve(ctx, ask{dc: dc, expired: ErrSecretsExpired,
		req: broker.Request{Client: r.Client, Server: r.Server, Target: target(dc), Description: r.Description,
			Command: fmt.Sprintf("write %d secret(s) to %s", len(r.Keys), r.Path), TimeoutSec: int(secretsWriteTimeout / time.Second),
			Secrets: &broker.Secrets{Path: r.Path, Keys: r.Keys}, Expiry: secretsExpiry},
		audit: func(outcome, reason string, waitMs int64) {
			base.Outcome, base.Reason, base.WaitMs = outcome, reason, waitMs
			h.auditFile(base)
		}})
	if err != nil {
		return none, err
	}
	defer ap.release()
	red = ap.red
	base.WaitMs, base.Description = ap.waitMs, red.Redact(r.Description)
	if ap.dc.SuPassword != "" { // saved during the wait
		return fail("error", ErrSecretsSu.Error(), ErrSecretsSu)
	}

	res, outcome, reason, err := h.writeSecrets(ctx, r, ap.dc, ap.values)
	if err != nil {
		return fail(outcome, reason, err)
	}
	base.Outcome = string(broker.Allowed)
	h.auditFile(base)
	return res, nil
}

// writeSecrets writes values over its own SFTP channel. On failure it returns
// the audit's outcome and reason, and err is what the AI sees.
func (h *Hub) writeSecrets(ctx context.Context, r SecretsRequest, dc sshx.DialConfig, values map[string]string) (res files.EnvResult, outcome, reason string, err error) {
	ctx, cancel := context.WithTimeout(ctx, secretsWriteTimeout)
	defer cancel()
	// In the job set, as in runTransfer: a server change ends the write.
	t := &aiTransfer{server: r.Server, cancel: cancel}
	h.files.add(t)
	defer h.files.remove(t)
	c, _, err := h.Registry().Get(r.Server, dc).NewSFTPOn()
	if err == nil {
		defer c.Close()
		// ctx alone does not stop pkg/sftp's calls. The grace lets a write
		// that has begun finish.
		stop := context.AfterFunc(ctx, func() { time.AfterFunc(cancelGrace, func() { c.Close() }) })
		defer stop()
		res, err = files.SetEnv(ctx, c, r.Path, values)
	}
	if err == nil {
		return res, "", "", nil
	}
	t.mu.Lock()
	ended := t.reason
	t.mu.Unlock()
	var refusal files.EnvError
	switch {
	case ended != "":
		return res, "error", ended, ErrServerChanged
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return res, "error", "timed out", sshx.ErrTimeout
	case ctx.Err() != nil:
		return res, "cancelled_running", "", ErrCancelledRunning
	case errors.As(err, &refusal):
		return res, "error", refusal.Error(), refusal
	}
	return res, "error", err.Error(), forAI(err)
}
