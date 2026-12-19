package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

// How long a "Letter Sealing is off" answer is trusted (connector: noE2EETTL).
const noE2EETTL = time.Hour

type peerKey struct {
	raw       int
	pub       string
	noE2EE    bool
	checkedAt time.Time
}

// decryptBody returns the plaintext body of a message, decrypting it when it
// is end-to-end encrypted. It follows the connector's decryptMessageBody:
// fetch the needed peer or group keys, try, and on failure refetch the exact
// key the message names and try once more.
func (a *App) decryptBody(ctx context.Context, mgr *e2ee.Manager, msg *line.Message, chatID string) (body string, failed bool) {
	if !needsDecryption(msg) {
		return msg.Text, false
	}
	if mgr == nil {
		return "", true
	}
	self := a.selfMid()
	a.ensurePeerKeyForMessage(ctx, mgr, msg, self)

	if isGroupMessage(msg) {
		a.clearGroupNoE2EE(chatID)
		if len(msg.Chunks) >= 5 {
			if gkID, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-1]); err == nil && gkID != 0 {
				if err := a.ensureGroupKey(ctx, mgr, chatID, gkID); err != nil {
					a.log.Debug().Str("error", sanitizeError(err)).Msg("Prefetching group key failed")
				}
			}
		}
		pt, keyID, err := mgr.DecryptGroupMessage(msg, chatID)
		if err == nil {
			return pt, false
		}
		if isTerminalCryptoError(err) || keyID == 0 {
			a.log.Debug().Str("error", sanitizeError(err)).Msg("Group message decryption failed")
			return "", true
		}
		if err := a.ensureGroupKey(ctx, mgr, chatID, keyID); err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Fetching group key failed")
			return "", true
		}
		pt, _, err = mgr.DecryptGroupMessage(msg, chatID)
		if err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Group message decryption failed after key refresh")
			return "", true
		}
		return pt, false
	}

	fromMe := msg.From == self
	pt, err := mgr.DecryptMessageV2(msg, fromMe)
	if err == nil {
		return pt, false
	}
	if isTerminalCryptoError(err) {
		return "", true
	}
	if _, _, errKey := mgr.MyKeyIDs(); errKey != nil {
		a.setNotice(noticeMissingKeys)
		return "", true
	}
	peerMid := msg.From
	if fromMe {
		peerMid = msg.To
	}
	fetched := false
	if len(msg.Chunks) >= 5 {
		peerKeyID := 0
		if id, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-2]); err == nil {
			peerKeyID = id
		}
		if fromMe {
			if id, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-1]); err == nil {
				peerKeyID = id
			}
		}
		if peerKeyID != 0 {
			_, _, errPeer := a.ensurePeerKeyByID(ctx, mgr, peerMid, peerKeyID)
			fetched = errPeer == nil
		}
	}
	if !fetched {
		if _, _, err := a.ensurePeerKey(ctx, mgr, peerMid); err != nil {
			a.log.Debug().Str("error", sanitizeError(err)).Msg("Fetching peer key failed")
		}
	}
	pt, err = mgr.DecryptMessageV2(msg, fromMe)
	if err != nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Message decryption failed after key refresh")
		return "", true
	}
	return pt, false
}

// ensurePeerKeyForMessage registers the public key of the other party of an
// encrypted message, mirroring the connector's ensurePeerKeyForMessage.
func (a *App) ensurePeerKeyForMessage(ctx context.Context, mgr *e2ee.Manager, msg *line.Message, self string) {
	if len(msg.Chunks) < 5 {
		return
	}
	// An encrypted message from a peer cached as Letter Sealing off means they
	// turned it on.
	a.keyMu.Lock()
	if cached, ok := a.peerKeys[msg.From]; ok && cached.noE2EE {
		delete(a.peerKeys, msg.From)
	}
	a.keyMu.Unlock()

	senderKeyID, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-2])
	if err != nil {
		return
	}
	myRaw, _, err := mgr.MyKeyIDs()
	if err != nil {
		return
	}
	if isGroupMessage(msg) {
		// Group chunks end with [senderKeyID, groupKeyID].
		if mgr.IsMyKey(senderKeyID) || mgr.HasPeerPublicKey(senderKeyID) {
			return
		}
		_, _, _ = a.ensurePeerKeyByID(ctx, mgr, msg.From, senderKeyID)
		return
	}
	receiverKeyID, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-1])
	if err != nil {
		return
	}
	peerRaw, peerMid := senderKeyID, msg.From
	if mgr.IsMyKey(senderKeyID) {
		peerRaw, peerMid = receiverKeyID, msg.To
	}
	if peerRaw == 0 || peerRaw == myRaw || mgr.HasPeerPublicKey(peerRaw) {
		return
	}
	if _, _, err := a.ensurePeerKeyByID(ctx, mgr, peerMid, peerRaw); err != nil {
		_, _, _ = a.ensurePeerKey(ctx, mgr, peerMid)
	}
}

// ensurePeerKey returns the current public key of a user, negotiating it with
// LINE if it isn't cached.
func (a *App) ensurePeerKey(ctx context.Context, mgr *e2ee.Manager, mid string) (int, string, error) {
	a.keyMu.Lock()
	cached, ok := a.peerKeys[mid]
	a.keyMu.Unlock()
	if ok {
		if cached.noE2EE {
			if time.Since(cached.checkedAt) < noE2EETTL {
				return 0, "", line.ErrNoUsableE2EEPublicKey
			}
		} else if cached.raw != 0 && cached.pub != "" {
			mgr.RegisterPeerPublicKey(cached.raw, cached.pub)
			return cached.raw, cached.pub, nil
		}
	}
	res, err := callResult(a, ctx, func(c *line.Client) (*line.E2EEPublicKey, error) {
		return c.NegotiateE2EEPublicKey(mid)
	})
	if err != nil {
		if line.IsNoUsableE2EEPublicKey(err) {
			a.keyMu.Lock()
			a.peerKeys[mid] = peerKey{noE2EE: true, checkedAt: time.Now()}
			a.keyMu.Unlock()
		}
		return 0, "", err
	}
	return a.storePeerKey(mgr, mid, res, 0)
}

// ensurePeerKeyByID fetches a specific key of a user (handles key rotation).
func (a *App) ensurePeerKeyByID(ctx context.Context, mgr *e2ee.Manager, mid string, keyID int) (int, string, error) {
	a.keyMu.Lock()
	cached, ok := a.peerKeys[mid]
	a.keyMu.Unlock()
	if ok && cached.raw == keyID && cached.pub != "" {
		mgr.RegisterPeerPublicKey(cached.raw, cached.pub)
		return cached.raw, cached.pub, nil
	}
	res, err := callResult(a, ctx, func(c *line.Client) (*line.E2EEPublicKey, error) {
		return c.GetE2EEPublicKey(mid, 1, keyID)
	})
	if err != nil {
		return 0, "", err
	}
	return a.storePeerKey(mgr, mid, res, keyID)
}

func (a *App) storePeerKey(mgr *e2ee.Manager, mid string, res *line.E2EEPublicKey, wantID int) (int, string, error) {
	keyID, err := res.KeyID.Int64()
	if err != nil {
		return 0, "", err
	}
	if wantID != 0 && int(keyID) != wantID {
		return 0, "", fmt.Errorf("fetched key ID %d does not match requested %d", keyID, wantID)
	}
	pk := peerKey{raw: int(keyID), pub: res.PublicKey}
	a.keyMu.Lock()
	a.peerKeys[mid] = pk
	a.keyMu.Unlock()
	mgr.RegisterPeerPublicKey(pk.raw, pk.pub)
	return pk.raw, pk.pub, nil
}

func (a *App) forgetPeerKey(mid string, raw int) {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()
	if a.peerKeys[mid].raw == raw {
		delete(a.peerKeys, mid)
	}
}

// ensureGroupKey makes sure a group key is unwrapped, remembering permanent
// failures so they aren't retried for every message.
func (a *App) ensureGroupKey(ctx context.Context, mgr *e2ee.Manager, chatID string, groupKeyID int) error {
	if mgr.HasGroupKey(chatID, groupKeyID) {
		return nil
	}
	generation, err := mgr.GroupKeyError(chatID, groupKeyID)
	if err != nil {
		return err
	}
	err = a.fetchGroupKey(ctx, mgr, chatID, groupKeyID)
	if errors.Is(err, e2ee.ErrMissingOwnPrivateKey) || errors.Is(err, line.ErrGroupKeyNotFound) ||
		errors.Is(err, line.ErrNoUsableE2EEGroupKey) {
		mgr.SetGroupKeyError(chatID, groupKeyID, err, generation)
	}
	return err
}

// fetchGroupKey fetches a group's shared key (the latest one for groupKeyID 0)
// and unwraps it. Unlike the connector, it never registers a new group key.
func (a *App) fetchGroupKey(ctx context.Context, mgr *e2ee.Manager, chatID string, groupKeyID int) error {
	sharedKey, err := callResult(a, ctx, func(c *line.Client) (*line.E2EEGroupSharedKey, error) {
		var key *line.E2EEGroupSharedKey
		var err error
		if groupKeyID > 0 {
			key, err = c.GetE2EEGroupSharedKey(chatID, groupKeyID)
		} else {
			key, err = c.GetLastE2EEGroupSharedKey(chatID)
		}
		return key, groupKeyFetchError(groupKeyID, err)
	})
	if err != nil {
		return err
	}
	if sharedKey == nil {
		return fmt.Errorf("no group shared key returned")
	}
	if _, _, err := a.ensurePeerKey(ctx, mgr, sharedKey.Creator); err != nil {
		return fmt.Errorf("failed to ensure creator key: %w", err)
	}
	if _, _, err := a.ensurePeerKeyByID(ctx, mgr, sharedKey.Creator, sharedKey.CreatorKeyID); err != nil {
		return fmt.Errorf("failed to ensure creator key id %d: %w", sharedKey.CreatorKeyID, err)
	}
	if _, err := mgr.UnwrapGroupSharedKey(chatID, sharedKey); err != nil {
		return fmt.Errorf("failed to unwrap group key: %w", err)
	}
	return nil
}

// groupKeyFetchError classifies group key errors like the connector does.
func groupKeyFetchError(groupKeyID int, err error) error {
	if groupKeyID == 0 && line.IsNotAMemberError(err) {
		return fmt.Errorf("%w: latest group key lookup reported not a member: %w", line.ErrNoUsableE2EEGroupKey, err)
	}
	if line.IsGroupKeyNotFound(err) {
		return fmt.Errorf("%w: %w", line.ErrGroupKeyNotFound, err)
	}
	if line.IsNoUsableE2EEGroupKey(err) {
		return fmt.Errorf("%w: %w", line.ErrNoUsableE2EEGroupKey, err)
	}
	return err
}

func (a *App) isGroupNoE2EE(chatID string) bool {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()
	checkedAt, ok := a.noE2EEGroups[chatID]
	return ok && time.Since(checkedAt) < noE2EETTL
}

func (a *App) markGroupNoE2EE(chatID string) {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()
	if a.noE2EEGroups == nil {
		a.noE2EEGroups = make(map[string]time.Time)
	}
	a.noE2EEGroups[chatID] = time.Now()
}

func (a *App) clearGroupNoE2EE(chatID string) {
	a.keyMu.Lock()
	defer a.keyMu.Unlock()
	delete(a.noE2EEGroups, chatID)
}

// registerGroupKey creates a group key for chatID and registers it with LINE,
// wrapped for every member. It mirrors the connector's
// registerGroupKeyWithCrypto: LINE returns the members to wrap the key for
// (including this account); when membership changes meanwhile, it retries once.
func (a *App) registerGroupKey(ctx context.Context, mgr *e2ee.Manager, chatID string) error {
	self := a.selfMid()
	for attempt := 0; ; attempt++ {
		pubKeys, err := callResult(a, ctx, func(c *line.Client) (map[string]line.E2EEPeerPublicKey, error) {
			return c.GetLastE2EEPublicKeys(chatID)
		})
		if err != nil {
			return fmt.Errorf("get member keys: %w", err)
		}
		if len(pubKeys) == 0 {
			return fmt.Errorf("%w: LINE returned no members for the group key", line.ErrNoUsableE2EEGroupKey)
		}
		if _, ok := pubKeys[self]; !ok {
			return fmt.Errorf("%w: the group key members don't include this account", line.ErrNoUsableE2EEGroupKey)
		}
		members := make([]string, 0, len(pubKeys))
		keyIDs := make([]int, 0, len(pubKeys))
		pubs := make([]string, 0, len(pubKeys))
		for mid, pk := range pubKeys {
			if !isUserMID(mid) || pk.KeyID <= 0 || pk.KeyData == "" {
				return fmt.Errorf("%w: incomplete member key", line.ErrNoUsableE2EEGroupKey)
			}
			members = append(members, mid)
			keyIDs = append(keyIDs, pk.KeyID)
			pubs = append(pubs, pk.KeyData)
		}
		wrapped, err := mgr.WrapRegistrationGroupKey(pubs)
		if err != nil {
			return fmt.Errorf("wrap group key: %w", err)
		}
		if len(wrapped) != len(members) {
			return errors.New("wrapped group key count does not match members")
		}
		err = a.call(ctx, func(c *line.Client) error {
			return c.RegisterE2EEGroupKey(1, chatID, members, keyIDs, wrapped)
		})
		if attempt == 0 && line.IsE2EEGroupMemberMismatch(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("register group key: %w", err)
		}
		a.log.Info().Int("members", len(members)).Msg("Registered a new group key")
		return nil
	}
}

// registerAndFetchGroupKey registers a new group key and loads it for sending.
func (a *App) registerAndFetchGroupKey(ctx context.Context, mgr *e2ee.Manager, chatID string) error {
	if err := a.registerGroupKey(ctx, mgr, chatID); err != nil {
		return fmt.Errorf("could not create the group's encryption key: %w", err)
	}
	if err := a.fetchGroupKey(ctx, mgr, chatID, 0); err != nil {
		return fmt.Errorf("could not load the new group key: %w", err)
	}
	return nil
}
