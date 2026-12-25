package inbound

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/heddles/agent-orca/internal/postgresql"
	"github.com/heddles/agent-orca/internal/redact"
)

type postingAdapter struct {
	*fakeAdapter
	places, texts []string
	fail          error
}

func (p *postingAdapter) Post(_ context.Context, _ Connection, place, header, body string) error {
	p.places, p.texts = append(p.places, place), append(p.texts, header+" "+body)
	return p.fail
}

func TestPostToAppStaysInsideTheTenant(t *testing.T) {
	const token = "xoxb-a-very-secret-token"
	f := newFixture(t)
	ad := &postingAdapter{fakeAdapter: f.ad}
	reg := NewRegistry()
	reg.Register(ad)
	f.p.Registry = reg
	f.p.Secrets = func(context.Context, string, string) (map[string][]byte, error) {
		return map[string][]byte{"botToken": []byte(token)}, nil
	}
	app := func(id, tenant, name string, enabled bool) {
		f.st.conns[id] = postgresql.InboundConnection{ID: id, TenantID: tenant, Kind: "fake", Name: name, Enabled: enabled, SecretRef: "s", Config: []byte(`{}`)}
	}
	app("a", "t-1", "orca-bot", true)
	app("b", "t-2", "other-bot", true)
	app("c", "t-1", "off-bot", false)
	// An agent's own channel is not a shared app, whatever its name.
	f.st.conns["d"] = postgresql.InboundConnection{ID: "d", TenantID: "t-1", Kind: "fake", Name: "own-channel", Namespace: "ns", Agent: "a", Enabled: true}
	render := func(r *redact.Registry) (string, string) { return "report", r.String("with " + token) }
	ctx := context.Background()

	for name, tc := range map[string]struct{ tenant, app, want string }{
		"another tenant's app": {"t-1", "other-bot", "no shared"},
		"no tenant id":         {"", "orca-bot", "no id"},
		"turned off":           {"t-1", "off-bot", "turned off"},
		"an agent's channel":   {"t-1", "own-channel", "no shared"},
		"unknown":              {"t-1", "nope", "no shared"},
	} {
		if err := f.p.PostToApp(ctx, tc.tenant, "fake", tc.app, "C1", render); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		if err := f.p.CheckApp(ctx, tc.tenant, "fake", tc.app); err == nil {
			t.Errorf("%s: CheckApp passed", name)
		}
	}
	if len(ad.places) != 0 {
		t.Fatalf("posted: %v", ad.places)
	}

	if err := f.p.PostToApp(ctx, "t-1", "fake", "orca-bot", "C1", render); err != nil {
		t.Fatal(err)
	}
	if len(ad.places) != 1 || ad.places[0] != "C1" || strings.Contains(ad.texts[0], token) {
		t.Errorf("places = %v, texts = %q", ad.places, ad.texts)
	}
	ad.fail = errors.New("refused for " + token)
	if err := f.p.PostToApp(ctx, "t-1", "fake", "orca-bot", "C1", render); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("the error must not hold the token: %v", err)
	}
}

type directPostingAdapter struct {
	*postingAdapter
	openedUsers []string
	dmPlace     string
	openFail    error
}

func (d *directPostingAdapter) OpenDirect(_ context.Context, _ Connection, userID string) (string, error) {
	d.openedUsers = append(d.openedUsers, userID)
	if d.openFail != nil {
		return "", d.openFail
	}
	return d.dmPlace, nil
}

func TestPostDirectToAppStaysInsideTheTenantAndMasksSecrets(t *testing.T) {
	const token = "xoxb-a-very-secret-dm-token"
	f := newFixture(t)
	postAd := &postingAdapter{fakeAdapter: f.ad}
	ad := &directPostingAdapter{postingAdapter: postAd, dmPlace: "D0USER1"}
	reg := NewRegistry()
	reg.Register(ad)
	f.p.Registry = reg
	f.p.Secrets = func(context.Context, string, string) (map[string][]byte, error) {
		return map[string][]byte{"botToken": []byte(token)}, nil
	}
	f.st.conns["a"] = postgresql.InboundConnection{ID: "a", TenantID: "t-1", Kind: "fake", Name: "orca-bot", Enabled: true, SecretRef: "s", Config: []byte(`{}`)}
	f.st.conns["b"] = postgresql.InboundConnection{ID: "b", TenantID: "t-2", Kind: "fake", Name: "other-bot", Enabled: true, SecretRef: "s", Config: []byte(`{}`)}
	f.st.conns["c"] = postgresql.InboundConnection{ID: "c", TenantID: "t-1", Kind: "fake", Name: "off-bot", Enabled: false, SecretRef: "s", Config: []byte(`{}`)}
	f.st.conns["d"] = postgresql.InboundConnection{ID: "d", TenantID: "t-1", Kind: "fake", Name: "own-channel", Namespace: "ns", Agent: "a", Enabled: true}

	render := func(r *redact.Registry) (string, string) { return "notice", r.String("body " + token) }
	ctx := context.Background()

	// Cross-tenant, empty tenant, disabled, agent-owned, and unknown apps are rejected.
	for name, tc := range map[string]struct{ tenant, app, want string }{
		"another tenant's app": {"t-1", "other-bot", "no shared"},
		"no tenant id":         {"", "orca-bot", "no id"},
		"turned off":           {"t-1", "off-bot", "turned off"},
		"an agent's channel":   {"t-1", "own-channel", "no shared"},
		"unknown":              {"t-1", "nope", "no shared"},
	} {
		if err := f.p.PostDirectToApp(ctx, tc.tenant, "fake", tc.app, "U0123ABCD", render); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if len(ad.openedUsers) != 0 || len(postAd.places) != 0 {
		t.Fatalf("unexpected DM calls: opened=%v posted=%v", ad.openedUsers, postAd.places)
	}

	// Happy path opens the DM and posts to the returned place with secrets masked.
	if err := f.p.PostDirectToApp(ctx, "t-1", "fake", "orca-bot", "U0123ABCD", render); err != nil {
		t.Fatal(err)
	}
	if len(ad.openedUsers) != 1 || ad.openedUsers[0] != "U0123ABCD" {
		t.Fatalf("openedUsers = %v", ad.openedUsers)
	}
	if len(postAd.places) != 1 || postAd.places[0] != "D0USER1" || strings.Contains(postAd.texts[0], token) {
		t.Errorf("places = %v, texts = %q", postAd.places, postAd.texts)
	}

	// Errors from OpenDirect and Post never leak the bot token.
	ad.openFail = errors.New("open failed for " + token)
	if err := f.p.PostDirectToApp(ctx, "t-1", "fake", "orca-bot", "U0123ABCD", render); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("OpenDirect error leaked token: %v", err)
	}
	ad.openFail = nil
	postAd.fail = errors.New("post failed for " + token)
	if err := f.p.PostDirectToApp(ctx, "t-1", "fake", "orca-bot", "U0123ABCD", render); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("Post error leaked token: %v", err)
	}

	// An adapter that implements Poster but not DirectOpener is refused cleanly.
	reg2 := NewRegistry()
	reg2.Register(&postingAdapter{fakeAdapter: f.ad})
	f.p.Registry = reg2
	if err := f.p.PostDirectToApp(ctx, "t-1", "fake", "orca-bot", "U0123ABCD", render); err == nil || !strings.Contains(err.Error(), "cannot open direct messages") {
		t.Errorf("non-DirectOpener err = %v", err)
	}
}
