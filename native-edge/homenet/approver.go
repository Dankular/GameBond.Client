package homenet

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Approver is the one place in GameBond that can make HomeNet change something, and only when a person asked: the GUI
// calls it when the user presses Approve or Reject on a proposal. It uses HomeNet's separate approval token
// (.runtime/approve.token), read at call time and never stored, logged or given to any agent or MCP tool, so an agent
// that can propose a change cannot approve it.
type Approver struct {
	base      string // http://127.0.0.1:8081
	tokenFile string
	http      *http.Client
}

var proposalID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// NewApprover is for the HomeNet that the MCP config points at: the approval token sits next to the MCP token.
func NewApprover(cfg Config) *Approver {
	t := cfg.Timeout
	if t <= 0 || t < 30*time.Second {
		t = 60 * time.Second // an approved reboot can take a while to be accepted
	}
	return &Approver{
		base:      "http://127.0.0.1:8081",
		tokenFile: filepath.Join(filepath.Dir(cfg.TokenFile), "approve.token"),
		http:      &http.Client{Timeout: t},
	}
}

// Decide approves or rejects one proposal and returns HomeNet's JSON answer (the proposal with its outcome).
func (a *Approver) Decide(ctx context.Context, id string, approve bool) (string, error) {
	if !proposalID.MatchString(id) {
		return "", fmt.Errorf("not a proposal id")
	}
	tok, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return "", fmt.Errorf("%w (no approval token yet: HomeNet creates it on first start)", ErrDown)
	}
	verb := "reject"
	if approve {
		verb = "approve"
	}
	u := a.base + "/api/v1/proposals/" + url.PathEscape(id) + "/" + verb
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := a.http.Do(req)
	if err != nil {
		return "", ErrDown
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HomeNet answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}
