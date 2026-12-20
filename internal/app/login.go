package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

const loginTimeout = 10 * time.Minute

var errAlreadyLoggedIn = errors.New("already logged in")

type loginProc struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// StartQRLogin begins a QR login (connector: login_qr.go). Progress is
// reported through Status().Login.
func (a *App) StartQRLogin() error {
	ctx, err := a.beginLogin("qr")
	if err != nil {
		return err
	}
	a.loginWG.Go(func() { a.finishAttempt(ctx, a.qrLogin(ctx)) })
	return nil
}

// StartEmailLogin begins an email and password login (connector: the
// LineEmailLogin flow). The password is never stored.
func (a *App) StartEmailLogin(email, password string) error {
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return errors.New("email and password are required")
	}
	ctx, err := a.beginLogin("email")
	if err != nil {
		return err
	}
	a.loginWG.Go(func() { a.finishAttempt(ctx, a.emailLogin(ctx, email, password)) })
	return nil
}

// CancelLogin aborts an ongoing login attempt.
func (a *App) CancelLogin() {
	a.mu.Lock()
	proc := a.login
	a.login = nil
	if proc != nil {
		a.loginState = LoginState{Step: StepIdle}
		a.qrPNG = nil
	}
	a.mu.Unlock()
	if proc != nil {
		proc.cancel()
		a.publishStatus()
	}
}

// QRCodePNG returns the current login QR code, if any.
func (a *App) QRCodePNG() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.qrPNG
}

func (a *App) beginLogin(method string) (context.Context, error) {
	a.mu.Lock()
	if a.sess.LoggedIn() {
		a.mu.Unlock()
		return nil, errAlreadyLoggedIn
	}
	if old := a.login; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout)
	a.login = &loginProc{ctx: ctx, cancel: cancel}
	a.loginState = LoginState{Method: method, Step: StepStarting}
	a.qrPNG = nil
	a.mu.Unlock()
	a.publishStatus()
	return ctx, nil
}

// setLoginState updates the state of the attempt that owns ctx.
func (a *App) setLoginState(ctx context.Context, update func(*LoginState)) {
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	update(&a.loginState)
	a.mu.Unlock()
	a.publishStatus()
}

// finishAttempt records the result of a login attempt.
func (a *App) finishAttempt(ctx context.Context, err error) {
	if ctx.Err() != nil && err == nil {
		err = ctx.Err()
	}
	a.mu.Lock()
	if a.login == nil || a.login.ctx != ctx {
		// Canceled by the user or superseded by another attempt.
		a.mu.Unlock()
		return
	}
	a.login.cancel()
	a.login = nil
	a.qrPNG = nil
	if err != nil {
		a.loginState = LoginState{Method: a.loginState.Method, Step: StepError, Error: loginErrorMessage(err)}
	} else {
		a.loginState = LoginState{Step: StepIdle}
	}
	a.mu.Unlock()
	if err != nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("LINE login failed")
	}
	a.publishStatus()
}

// reusableCertificate returns the saved certificate if it can be used to skip
// the PIN step. Like the connector, it is only used when E2EE keys from an
// earlier login exist, because a login without PIN doesn't return the keychain.
func (a *App) reusableCertificate() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess == nil || (!a.sess.NoE2EE && len(a.sess.ExportedKeyMap) == 0) {
		return ""
	}
	return a.sess.Certificate
}

func (a *App) qrLogin(ctx context.Context) error {
	client := newClient("")
	defer func() { client.LoginAttempt.Close() }()
	session, qr, err := client.StartQRLogin(ctx)
	if err != nil {
		return err
	}
	png, err := qrcode.Encode(qr.CallbackURL, qrcode.Medium, 320)
	if err != nil {
		return fmt.Errorf("render QR code: %w", err)
	}
	a.mu.Lock()
	if ctx.Err() == nil {
		a.qrPNG = png
	}
	a.mu.Unlock()
	a.setLoginState(ctx, func(s *LoginState) { s.Step = StepQR; s.QRSeq++ })

	timeout := time.Duration(qr.LongPollingIntervalSeconds) * time.Second
	if timeout <= 0 {
		timeout = 150 * time.Second
	}
	count := max(1, min(qr.LongPollingMaxCount, 10))
	for attempt := 0; ; attempt++ {
		err = client.CheckQRCodeVerifiedContext(ctx, session, timeout)
		if err == nil || ctx.Err() != nil || attempt+1 >= count || !line.IsQRLoginPollExpired(err) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(time.Second<<attempt, 30*time.Second)):
		}
	}
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.qrPNG = nil
	a.mu.Unlock()

	certificate := a.reusableCertificate()
	verified, err := client.VerifyQRCertificate(ctx, session, certificate)
	if err != nil {
		return err
	}
	if !verified {
		pin, err := client.CreatePinCode(ctx, session)
		if err != nil {
			return err
		}
		a.setLoginState(ctx, func(s *LoginState) { s.Step = StepPIN; s.PIN = pin })
		if err := client.CheckPinCodeVerifiedContext(ctx, session); err != nil {
			return err
		}
	}
	a.setLoginState(ctx, func(s *LoginState) { s.Step = StepFinishing; s.PIN = "" })
	res, err := client.QRCodeLoginV2(ctx, session)
	if err != nil {
		if strings.Contains(err.Error(), "V3_TOKEN_CLIENT_LOGGED_OUT") {
			return errors.New("LINE logged out the new QR session. Try the email login instead")
		}
		return err
	}
	return a.finishLogin(ctx, res)
}

func (a *App) emailLogin(ctx context.Context, email, password string) error {
	res, err := newClient("").LoginContext(ctx, email, password, a.reusableCertificate())
	if err != nil {
		return err
	}
	defer func() { res.Attempt.Close() }()
	if res.AuthToken != "" {
		a.setLoginState(ctx, func(s *LoginState) { s.Step = StepFinishing })
		return a.finishLogin(ctx, res)
	}
	if (res.Type == 3 || res.Type == 0) && res.Verifier != "" {
		pin := res.Pin
		if res.PinCode != "" {
			pin = res.PinCode
		}
		a.setLoginState(ctx, func(s *LoginState) { s.Step = StepPIN; s.PIN = pin })
		waiter := newClient("")
		waiter.LoginAttempt = res.Attempt
		verified, err := waiter.WaitForLogin(res.Verifier, res.NoE2EE)
		if err != nil {
			return err
		}
		if verified.AuthToken == "" && (verified.TokenV3IssueResult == nil || verified.TokenV3IssueResult.AccessToken == "") {
			return errors.New("LINE did not confirm the login")
		}
		a.setLoginState(ctx, func(s *LoginState) { s.Step = StepFinishing; s.PIN = "" })
		return a.finishLogin(ctx, verified)
	}
	return errors.New("LINE asked for a verification step this helper doesn't support. Try the QR login")
}

// finishLogin verifies the new token, exports the E2EE keychain and installs
// the session. It mirrors the connector's finishLogin.
func (a *App) finishLogin(ctx context.Context, res *line.LoginResult) error {
	token := res.AuthToken
	refreshToken := ""
	if res.TokenV3IssueResult != nil {
		if token == "" {
			token = res.TokenV3IssueResult.AccessToken
		}
		refreshToken = res.TokenV3IssueResult.RefreshToken
	}
	if token == "" {
		return errors.New("missing access token in login result")
	}
	client := newClient(token)
	client.LoginAttempt = res.Attempt
	profile, err := client.GetProfileContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to verify token: %w", err)
	}
	mid := profile.Mid
	if mid == "" || (res.Mid != "" && res.Mid != mid) {
		return errors.New("login result does not match verified LINE account")
	}

	a.mu.Lock()
	var old *store.Session
	if a.sess != nil && a.sess.Mid == mid {
		cp := *a.sess
		old = &cp
	}
	a.mu.Unlock()

	sess := &store.Session{
		Mid:          mid,
		Name:         profile.DisplayName,
		AccessToken:  token,
		RefreshToken: refreshToken,
		Certificate:  res.Certificate,
		NoE2EE:       res.NoE2EE,
	}
	if sess.Name == "" {
		sess.Name = "LINE user"
	}
	if sess.Certificate == "" && old != nil {
		sess.Certificate = old.Certificate
	}
	if old != nil {
		// Same account: chats muted in the helper stay muted.
		sess.MutedChats = slices.Clone(old.MutedChats)
	}

	if res.EncryptedKeyChain != "" && res.E2EEPublicKey != "" {
		exported, err := exportLoginKeys(client, res)
		switch {
		case err == nil:
			sess.ExportedKeyMap = exported
			if old != nil {
				sess.ExportedKeyMap = mergeKeyMaps(old.ExportedKeyMap, exported)
			}
			sess.E2EEKeyID = res.E2EEKeyID
		case old != nil && len(old.ExportedKeyMap) > 0 && !isTerminalCryptoError(err):
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Exporting E2EE keys failed, keeping the saved keys")
			sess.ExportedKeyMap, sess.E2EEKeyID = old.ExportedKeyMap, old.E2EEKeyID
		default:
			return fmt.Errorf("export login E2EE keys: %w", err)
		}
	} else if old != nil && len(old.ExportedKeyMap) > 0 {
		// The certificate skipped the PIN step, so LINE sent no keychain. Keep
		// the saved keys unless the account has a newer key than all of them.
		if keysOutdated(client, mid, old.ExportedKeyMap) {
			a.mu.Lock()
			if a.sess != nil && a.sess.Mid == mid {
				a.sess.Certificate = ""
				a.saveLocked()
			}
			a.mu.Unlock()
			return errors.New("your LINE encryption key changed. Log in again; LINE will ask for a PIN this time")
		}
		sess.ExportedKeyMap, sess.E2EEKeyID = old.ExportedKeyMap, old.E2EEKeyID
	}
	if !sess.NoE2EE && len(sess.ExportedKeyMap) == 0 {
		a.mu.Lock()
		if a.sess != nil {
			a.sess.Certificate = ""
			a.saveLocked()
		}
		a.mu.Unlock()
		return errors.New("LINE did not send the encryption keychain. Log in again")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.Lock()
	if a.login == nil || a.login.ctx != ctx {
		a.mu.Unlock()
		return context.Canceled
	}
	a.sess = sess
	a.notice = ""
	a.saveLocked()
	a.mu.Unlock()
	a.log.Info().Msg("Logged in to LINE")
	a.resetChats()
	a.startRun()
	return nil
}

// exportLoginKeys unwraps the E2EE keychain LINE sent with the login, using
// the login attempt's crypto runner (connector: exportLoginE2EEKeys).
func exportLoginKeys(client *line.Client, res *line.LoginResult) (map[string]string, error) {
	if res.Attempt == nil {
		return nil, errors.New("missing E2EE login attempt")
	}
	mgr := e2ee.NewManagerWithRunner(res.Attempt.Runner)
	defer mgr.Close()
	ei3, err := client.GetEncryptedIdentityV3()
	if err != nil {
		return nil, fmt.Errorf("get EncryptedIdentityV3: %w", err)
	}
	if err := mgr.InitStorage(ei3.WrappedNonce, ei3.KDFParameter1, ei3.KDFParameter2); err != nil {
		return nil, fmt.Errorf("init storage: %w", err)
	}
	exported, err := mgr.InitFromLoginKeyChain(res.E2EEPublicKey, res.EncryptedKeyChain)
	if err != nil {
		return nil, fmt.Errorf("init from login keychain: %w", err)
	}
	return exported, nil
}

// keysOutdated reports whether the account's current key is newer than every
// saved key (connector: storedE2EEKeysOutdated).
func keysOutdated(client *line.Client, mid string, exported map[string]string) bool {
	pub, err := client.NegotiateE2EEPublicKey(mid)
	if err != nil {
		return false
	}
	current, err := pub.KeyID.Int64()
	if err != nil || current <= 0 {
		return false
	}
	for id := range exported {
		if stored, err := strconv.ParseInt(id, 10, 64); err != nil || stored >= current {
			return false
		}
	}
	return true
}

func mergeKeyMaps(previous, current map[string]string) map[string]string {
	merged := make(map[string]string, len(previous)+len(current))
	maps.Copy(merged, previous)
	maps.Copy(merged, current)
	return merged
}

var reLoginReason = regexp.MustCompile(`"(?:reason|alertMessage)"\s*:\s*"((?:[^"\\]|\\.)+)"`)

// loginErrorMessage turns a login error into a short message for the UI.
func loginErrorMessage(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "The login timed out. Try again."
	}
	var qrErr *line.QRError
	if errors.As(err, &qrErr) {
		if line.IsQRLoginPollExpired(err) {
			return "The QR code expired. Try again."
		}
		if qrErr.AlertMessage != "" {
			return qrErr.AlertMessage
		}
		if qrErr.Reason != "" {
			return qrErr.Reason
		}
	}
	if m := reLoginReason.FindStringSubmatch(err.Error()); m != nil {
		if reason, uerr := strconv.Unquote(`"` + m[1] + `"`); uerr == nil {
			return reason
		}
		return m[1]
	}
	return sanitizeError(err)
}
