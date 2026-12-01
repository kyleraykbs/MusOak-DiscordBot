package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/kyleraykbs/MusOak/pkg/client"

	"github.com/kyleraykbs/MusOak-DiscordBot/internal/config"
	"github.com/kyleraykbs/MusOak-DiscordBot/internal/state"
)

// accounts owns every musoak session the bot holds: the placeholder account's
// own, and each linked user's. A session lasts while it is used. The
// placeholder signs in again with its configured password when its session
// ends; a linked user's password is never kept, so when the server ends their
// session (they changed their password, or signed everything out) the link is
// dropped and they are asked to /link again.
type accounts struct {
	serverURL string
	// serverPassword is the MusOak server's own password, for a private
	// server; sent with every request.
	serverPassword string
	username       string
	password       string
	displayName    string
	store          *state.Store
	logger         *slog.Logger

	mu     sync.Mutex
	token  string // the placeholder's current session
	userID string // the placeholder's own account id, once known
	// checked is when each linked user's session was last confirmed with the
	// server, by Discord id.
	checked map[string]time.Time
}

// linkCheckEvery is how often a linked session is confirmed with the server. A
// server treats a token it no longer knows as nobody signed in rather than an
// error, so most requests would carry on anonymously instead of failing:
// asking who the token is is the only way to notice the session ended.
var linkCheckEvery = 5 * time.Minute

func newAccounts(cfg *config.Config, store *state.Store, logger *slog.Logger) *accounts {
	return &accounts{
		serverURL:      cfg.ServerURL,
		serverPassword: cfg.ServerPassword,
		username:       cfg.Account.Username,
		password:       cfg.Account.Password,
		displayName:    cfg.Account.DisplayName,
		store:          store,
		logger:         logger,
	}
}

// client is a MusOak client for the configured server, signed in with token
// when there is one. Every client the bot makes comes from here, so each one
// carries the server's own password.
func (a *accounts) client(token string) *client.Client {
	options := []client.Option{}
	if a.serverPassword != "" {
		options = append(options, client.WithServerPassword(a.serverPassword))
	}
	if token != "" {
		options = append(options, client.WithToken(token))
	}
	return client.New(a.serverURL, options...)
}

// login exchanges the placeholder credentials for a session token.
func (a *accounts) login(ctx context.Context) (string, error) {
	auth, err := a.client("").Login(ctx, a.username, a.password)
	if err != nil {
		return "", fmt.Errorf("login as %q: %w", a.username, err)
	}
	a.mu.Lock()
	a.token = auth.Token
	a.userID = auth.User.ID
	a.mu.Unlock()
	return auth.Token, nil
}

// placeholderID is the account id of the placeholder, once a login has named
// it. Empty before that.
func (a *accounts) placeholderID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.userID
}

func (a *accounts) currentToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token
}

// withPlaceholder runs fn as the placeholder account, logging in once more
// when the session turns out to be dead.
func (a *accounts) withPlaceholder(ctx context.Context, fn func(*client.Client) error) error {
	token := a.currentToken()
	if token == "" {
		var err error
		if token, err = a.login(ctx); err != nil {
			return err
		}
	}
	err := fn(a.client(token))
	if err == nil || !client.IsUnauthorized(err) {
		return err
	}
	if token, err = a.login(ctx); err != nil {
		return fmt.Errorf("session expired: %w", err)
	}
	return fn(a.client(token))
}

// withUser runs fn as the linked account. It reports whether the Discord user
// is linked at all; an unlinked one is not an error, the caller decides.
func (a *accounts) withUser(ctx context.Context, discordID string, fn func(*client.Client) error) (bool, error) {
	link, ok, err := a.store.LinkOf(ctx, discordID)
	if err != nil || !ok {
		return ok, err
	}
	user := a.client(link.Token)
	if !a.recentlyChecked(discordID) {
		me, meErr := user.Me(ctx)
		switch {
		case meErr == nil && me.Authenticated:
			a.markChecked(discordID)
		case meErr == nil:
			return true, a.sessionEnded(ctx, discordID)
		case client.IsUnauthorized(meErr):
			return true, a.refused(ctx, discordID, meErr)
		default:
			// The server could not say: the command finds out for itself.
		}
	}
	err = fn(user)
	if err == nil || !client.IsUnauthorized(err) {
		return true, err
	}
	return true, a.refused(ctx, discordID, err)
}

// refused answers a linked user's request the server refused: their session
// ended - unless the server refuses everybody, which is its own password not
// matching the bot's, and no reason to drop anybody's link.
func (a *accounts) refused(ctx context.Context, discordID string, err error) error {
	// The bot's own account is the control: if it is refused too, the fault
	// is the bot's access to the server, not this person's session.
	ownErr := a.withPlaceholder(ctx, func(c *client.Client) error { _, err := c.Me(ctx); return err })
	if ownErr != nil && client.IsUnauthorized(ownErr) {
		return fmt.Errorf("the MusOak server refused the bot (is its server password right?): %w", err)
	}
	return a.sessionEnded(ctx, discordID)
}

func (a *accounts) recentlyChecked(discordID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.checked[discordID]
	return ok && time.Since(at) < linkCheckEvery
}

func (a *accounts) markChecked(discordID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checked == nil {
		a.checked = map[string]time.Time{}
	}
	a.checked[discordID] = time.Now()
}

// sessionEnded drops a link whose session the server has ended and says so.
func (a *accounts) sessionEnded(ctx context.Context, discordID string) error {
	a.mu.Lock()
	delete(a.checked, discordID)
	a.mu.Unlock()
	// The server ended the session: a password change, or everything signed
	// out. Without their password there is nothing to sign in again with, and
	// a link that only ever fails is worse than none.
	if forgetErr := a.store.Unlink(ctx, discordID); forgetErr != nil {
		a.logger.Warn("link: could not drop an ended session", "discord", discordID, "error", forgetErr)
	}
	return ErrSessionEnded
}

// ErrSessionEnded is what a linked user hears when the server has ended the
// session /link signed in.
var ErrSessionEnded = errors.New("your MusOak sign-in ended (a password change signs everything out) — `/link` again")

// requester runs fn as the Discord user when they are linked, and as the
// placeholder account when they are not — which is what makes an unlinked
// user's songs land under "Discord Bot".
func (a *accounts) requester(ctx context.Context, discordID string, fn func(*client.Client) error) (linked bool, err error) {
	if linked, err = a.withUser(ctx, discordID, fn); err != nil || linked {
		return linked, err
	}
	return false, a.withPlaceholder(ctx, fn)
}

// apiClient is the HTTP client for the PATCH below, the one call the SDK does
// not carry. http.DefaultClient has no timeout at all, which would leave
// startup hung on a server that accepts the connection and then never answers.
var apiClient = &http.Client{Timeout: client.DefaultTimeout}

// setDisplayName pins the placeholder account's display name — the name the
// room shows for every unlinked user's queue items.
func (a *accounts) setDisplayName(ctx context.Context) error {
	if a.displayName == "" {
		return nil
	}
	return a.withPlaceholder(ctx, func(c *client.Client) error {
		body, err := json.Marshal(map[string]string{"displayName": a.displayName})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
			c.BaseURL()+"/api/v1/me", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.Token())
		if a.serverPassword != "" {
			req.Header.Set(client.ServerPasswordHeader, a.serverPassword)
		}
		resp, err := apiClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("PATCH /me: %s", resp.Status)
		}
		return nil
	})
}
