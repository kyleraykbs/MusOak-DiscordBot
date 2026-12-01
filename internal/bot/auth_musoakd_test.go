package bot

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kyleraykbs/MusOak/pkg/client"

	"github.com/kyleraykbs/MusOak-DiscordBot/internal/musoakdtest"
	"github.com/kyleraykbs/MusOak-DiscordBot/internal/state"
)

// A private server: the bot gets in with the server's password, and without it
// does not.
func TestTheBotUsesAPrivateServersPassword(t *testing.T) {
	const password = "open-sesame"
	base := musoakdtest.StartPrivateServer(t, password)
	musoakdtest.Register(t, base, testPlaceholderUser, client.WithServerPassword(password))

	b := testBot(t, base, nil)
	if _, err := b.accounts.login(context.Background()); err == nil {
		t.Fatal("the bot signed in to a private server without its password")
	}
	b.accounts.serverPassword = password
	if _, err := b.accounts.login(context.Background()); err != nil {
		t.Fatalf("the bot could not sign in with the server's password: %v", err)
	}
	if _, err := b.accounts.client(b.accounts.currentToken()).Me(context.Background()); err != nil {
		t.Fatalf("a request as the placeholder failed: %v", err)
	}
	// The one request the bot makes by hand carries it too.
	if err := b.accounts.setDisplayName(context.Background()); err != nil {
		t.Fatalf("pinning the display name on a private server: %v", err)
	}
}

// A linked user's session is all the bot keeps. When the server ends it - a
// password change signs every other session out - the link is dropped and the
// person is told to link again; nothing signs them back in.
func TestAnEndedLinkSessionAsksToLinkAgain(t *testing.T) {
	base := musoakdtest.StartServer(t)
	musoakdtest.Register(t, base, testPlaceholderUser)
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := testBot(t, base, store)
	ctx := context.Background()
	defer func(every time.Duration) { linkCheckEvery = every }(linkCheckEvery)
	linkCheckEvery = 0

	auth, err := client.New(base).Register(ctx, "kyle", "first password")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutLink(ctx, linkFor("d1", "kyle", auth.Token)); err != nil {
		t.Fatal(err)
	}
	me := func(c *client.Client) error { _, err := c.Me(ctx); return err }
	if linked, err := b.accounts.withUser(ctx, "d1", me); err != nil || !linked {
		t.Fatalf("a fresh link did not work: %v %v", linked, err)
	}

	// The password changes from another session: the bot's ends.
	login, err := client.New(base).Login(ctx, "kyle", "first password")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.NewReader(`{"currentPassword":"first password","newPassword":"second password"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/me/password", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+login.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("change password: %d", resp.StatusCode)
	}
	time.Sleep(10 * time.Millisecond)

	linked, err := b.accounts.withUser(ctx, "d1", me)
	if !linked || !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("an ended session = (%v, %v), want ErrSessionEnded", linked, err)
	}
	if _, ok, _ := store.LinkOf(ctx, "d1"); ok {
		t.Fatal("a link whose session ended was kept")
	}
}
