package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sync"

	"github.com/dursofabio/agent-daemon/arp"
)

var skillDigestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// FetchSkill downloads the skill bundle (tar.gz) with the given SHA-256
// (README §6.5, GET /skills/{sha256}) with the device token. The caller
// reads and closes the body and verifies the digest.
//
// There is no total deadline (bundles can be large and links slow), but
// Options.DownloadIdleTimeout bounds both the wait for the response headers
// and every pause between body bytes. The body is requested without
// transfer compression, so the bytes read are the bytes that were hashed.
//
// Errors are *Error values. Those worth retrying (network failures, an idle
// timeout, 408, 429, 5xx, a 404 without the not_found problem code) match
// errors.Is(err, ErrTransient) and have Transient() == true, both from
// FetchSkill and from Read on the body; an idle timeout also unwraps to
// os.ErrDeadlineExceeded (a net.Error whose Timeout is true). The caller's
// own cancellation is never transient.
func (c *Client) FetchSkill(ctx context.Context, sha256 string) (io.ReadCloser, error) {
	path := arp.PathSkill(sha256)
	op := http.MethodGet + " " + path
	if !skillDigestRe.MatchString(sha256) {
		return nil, fmt.Errorf("arp client: %s: invalid sha256 %q", op, sha256)
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	// Started before Do: it also bounds the wait for the response headers.
	wd := newWatchdog(c.dlIdle, cancel)
	stop := func() { wd.stop(); cancel() }

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path), nil)
	if err != nil {
		stop()
		return nil, fmt.Errorf("arp client: %s: %w", op, err)
	}
	c.header(req.Header, true)
	req.Header.Set("Accept", "application/gzip, application/octet-stream, "+arp.ProblemContentType)
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := c.streamClient().Do(req)
	if err != nil {
		e := c.downloadError(op, parent, wd, err)
		stop()
		return nil, e
	}
	if resp.StatusCode != http.StatusOK {
		e := c.responseError(op, resp)
		resp.Body.Close()
		stop()
		return nil, e
	}
	wd.feed()
	return &skillBody{c: c, op: op, parent: parent, body: resp.Body, wd: wd, stop: stop}, nil
}

// downloadError wraps a transport or body read error.
func (c *Client) downloadError(op string, parent context.Context, wd *watchdog, err error) *Error {
	switch {
	case parent.Err() != nil:
		return &Error{Op: op, Err: err, canceled: true}
	case wd.expired():
		return &Error{Op: op, Err: fmt.Errorf("no data for %s (%s): %w", c.dlIdle, err.Error(), os.ErrDeadlineExceeded)}
	default:
		return &Error{Op: op, Err: err}
	}
}

// skillBody feeds the idle watchdog on every read and classifies errors.
type skillBody struct {
	c      *Client
	op     string
	parent context.Context
	body   io.ReadCloser
	wd     *watchdog
	stop   func()
	once   sync.Once
}

func (b *skillBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		b.wd.feed()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, b.c.downloadError(b.op, b.parent, b.wd, err)
	}
	return n, err
}

func (b *skillBody) Close() error {
	var err error
	b.once.Do(func() {
		err = b.body.Close()
		b.stop()
	})
	return err
}
