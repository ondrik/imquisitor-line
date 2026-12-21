package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"

	gen "github.com/beeper/line/pkg"
	"github.com/beeper/line/pkg/line"
	"github.com/beeper/line/pkg/ltsm"
)

var newClient = line.NewClient

// obsTokens shares the OBS access token (valid for about an hour) between
// the clients callResult creates: each line.Client starts with an empty
// cache, so without this every download and upload asked LINE for a new
// one. The cache belongs to one access token; a new token (refresh, new
// login) starts a new one, as the connector invalidates its cache then.
type obsTokens struct {
	mu    sync.Mutex
	token string
	cache *line.OBSTokenCache
}

func (o *obsTokens) forToken(tok string) *line.OBSTokenCache {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cache == nil || o.token != tok {
		o.token, o.cache = tok, &line.OBSTokenCache{}
	}
	return o.cache
}

// clientFor returns a client for the access token tok that shares the OBS
// token cache.
func (a *App) clientFor(tok string) *line.Client {
	c := newClient(tok)
	c.OBSTokenCache = a.obsTokens.forToken(tok)
	return c
}

// call runs fn with a client for the current access token. On an auth error it
// refreshes the token once and retries, like the connector's callLine.
func (a *App) call(ctx context.Context, fn func(*line.Client) error) error {
	_, err := callResult(a, ctx, func(c *line.Client) (struct{}, error) {
		return struct{}{}, fn(c)
	})
	return err
}

func callResult[T any](a *App, ctx context.Context, fn func(*line.Client) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	tok := a.token()
	if tok == "" {
		return zero, errNotLoggedIn
	}
	res, err := fn(a.clientFor(tok))
	if err == nil || !isTokenError(err) {
		return res, err
	}
	// OBS rejecting its token is an auth error too: don't reuse it.
	a.obsTokens.forToken(tok).Invalidate()
	if errRecover := a.recoverAuth(ctx, tok, err); errRecover != nil {
		return zero, errRecover
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	tok = a.token()
	res, err = fn(a.clientFor(tok))
	if line.IsLoggedOut(err) {
		_ = a.recoverAuth(ctx, tok, err)
	}
	return res, err
}

// recoverAuth handles an auth error that a request made with failedToken
// returned. A nil result means the request can be retried with a.token().
func (a *App) recoverAuth(ctx context.Context, failedToken string, cause error) error {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	var current, refresh string
	if a.sess != nil {
		current, refresh = a.sess.AccessToken, a.sess.RefreshToken
	}
	a.mu.Unlock()
	if current == "" {
		return errNotLoggedIn
	}
	if current != failedToken {
		// Another request already refreshed the token.
		return nil
	}
	if line.IsLoggedOut(cause) || refresh == "" {
		// The connector would log in again with a stored password here; this
		// helper doesn't store passwords, so a new login is needed.
		a.sessionEnded(cause)
		return fmt.Errorf("%w: %w", errSessionEnded, cause)
	}
	res, err := newClient(current).RefreshAccessToken(refresh)
	if err != nil {
		if line.IsLoggedOut(err) {
			a.sessionEnded(err)
			return fmt.Errorf("%w: %w", errSessionEnded, err)
		}
		return fmt.Errorf("refresh access token: %w", err)
	}
	a.mu.Lock()
	if a.sess != nil && a.sess.AccessToken == current {
		a.sess.AccessToken = res.AccessToken
		if res.RefreshToken != "" {
			a.sess.RefreshToken = res.RefreshToken
		}
		a.saveLocked()
	}
	a.mu.Unlock()
	a.log.Info().Msg("Refreshed LINE access token")
	return nil
}

// isTokenError mirrors the connector: E2EE key availability errors aren't
// auth errors even though LINE reports some of them like one.
func isTokenError(err error) bool {
	if line.IsNoUsableE2EEGroupKey(err) || line.IsNoUsableE2EEPublicKey(err) {
		return false
	}
	return line.IsAuthError(err)
}

func isTerminalCryptoError(err error) bool {
	return errors.Is(err, ltsm.ErrAbort) || errors.Is(err, gen.ErrRunnerClosed)
}

func isTransientError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	status := line.HTTPStatusCode(err)
	return status >= http.StatusInternalServerError || status == http.StatusTooManyRequests
}

var (
	reQuotedSecret = regexp.MustCompile(`(?i)"(access_?token|refresh_?token|authToken|certificate|accessToken|refreshToken|text|chunks|encryptedKeyChain|keyData|encryptedSharedKey)"\s*:\s*("(?:[^"\\]|\\.)*"|\[[^\]]*\])`)
	reLct          = regexp.MustCompile(`lct=[^\s;"]+`)
)

// sanitizeError returns an error message safe for logs: values that could be
// tokens or message contents are masked and the length is capped.
func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = reQuotedSecret.ReplaceAllString(msg, `"$1":"…"`)
	msg = reLct.ReplaceAllString(msg, "lct=…")
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	return strings.ToValidUTF8(msg, "")
}

// SanitizeError formats an error for the log without tokens or secrets.
func SanitizeError(err error) string { return sanitizeError(err) }
