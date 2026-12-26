package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/redact"
	"github.com/heddles/agent-orca/internal/schedule"
)

type chatPost struct {
	tenant, kind, app, place, userID, text string
	direct                                 bool
}

type fakeChat struct {
	mu          sync.Mutex
	posts       []chatPost
	checked     []chatPost
	missing     error
	directError error
}

func (f *fakeChat) CheckApp(_ context.Context, tenant, kind, app string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, chatPost{tenant: tenant, kind: kind, app: app})
	return f.missing
}

func (f *fakeChat) CheckDirectApp(_ context.Context, tenant, kind, app string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, chatPost{tenant: tenant, kind: kind, app: app, direct: true})
	if f.directError != nil {
		return f.directError
	}
	return f.missing
}

func (f *fakeChat) PostToApp(_ context.Context, tenant, kind, app, place string, render func(*redact.Registry) (string, string)) error {
	secrets := &redact.Registry{}
	secrets.Register("xoxb-the-bot-token-value")
	f.mu.Lock()
	defer f.mu.Unlock()
	header, body := render(secrets)
	f.posts = append(f.posts, chatPost{tenant: tenant, kind: kind, app: app, place: place, text: header + "\n" + body})
	return nil
}

func (f *fakeChat) PostDirectToApp(_ context.Context, tenant, kind, app, userID string, render func(*redact.Registry) (string, string)) error {
	secrets := &redact.Registry{}
	secrets.Register("xoxb-the-bot-token-value")
	f.mu.Lock()
	defer f.mu.Unlock()
	header, body := render(secrets)
	f.posts = append(f.posts, chatPost{tenant: tenant, kind: kind, app: app, userID: userID, text: header + "\n" + body, direct: true})
	return nil
}

func (f *fakeChat) all() []chatPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]chatPost(nil), f.posts...)
}

func slackNotify() *agentorcav1alpha1.ScheduleNotify {
	return &agentorcav1alpha1.ScheduleNotify{
		Slack: &agentorcav1alpha1.ScheduleSlackTarget{App: testSchedChatApp, ChannelID: "C0REPORTS", ChannelName: "#reports"},
		On:    []string{"Succeeded"}, IncludeOutput: true,
	}
}

func TestNotifyThroughASlackAppPostsOnceToTheChosenChannel(t *testing.T) {
	e, webhooks := notifyEnv(t, slackNotify())
	chat := &fakeChat{}
	e.r.Chat = chat
	run := e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, func(r *agentorcav1alpha1.AgentRun) {
		r.Status.Output = "all good <!channel> token xoxb-the-bot-token-value"
	})
	for range 3 {
		e.reconcile()
	}
	e.settle()
	got := chat.all()
	if len(got) != 1 {
		t.Fatalf("%d posts, want 1: %+v", len(got), got)
	}
	p := got[0]
	if p.tenant != schedTenant || p.kind != chatKindSlack || p.app != testSchedChatApp || p.place != "C0REPORTS" {
		t.Errorf("posted to %+v", p)
	}
	// The body is still Markdown: the app formats it and makes mentions inert.
	if !strings.Contains(p.text, "all good <!channel>") {
		t.Errorf("text = %q", p.text)
	}
	if strings.Contains(p.text, "xoxb-the-bot-token-value") {
		t.Errorf("the app's token was posted: %q", p.text)
	}
	if len(webhooks.all()) != 0 {
		t.Errorf("a TenantConfig channel was used too: %+v", webhooks.all())
	}
	var stored agentorcav1alpha1.AgentRun
	if err := e.cl.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: run}, &stored); err != nil {
		t.Fatal(err)
	}
	if v := stored.Annotations[schedule.AnnotationNotified]; v != "slack:orca-bot/C0REPORTS" {
		t.Errorf("claim = %q", v)
	}
	cond := meta.FindStatusCondition(e.schedule().Status.Conditions, agentorcav1alpha1.ScheduleConditionNotifyReady)
	if cond == nil || cond.Status != "True" {
		t.Errorf("NotifyReady = %+v", cond)
	}
}

func TestNotifySlackAppThatCannotBeUsedSetsTheCondition(t *testing.T) {
	e, _ := notifyEnv(t, slackNotify())
	e.r.Recorder = record.NewFakeRecorder(50)
	chat := &fakeChat{missing: errors.New(`the chat app "orca-bot" is turned off`)}
	e.r.Chat = chat
	e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, nil)
	e.reconcile()
	e.settle()
	if len(chat.all()) != 0 {
		t.Fatalf("posted although the app cannot be used: %+v", chat.all())
	}
	cond := meta.FindStatusCondition(e.schedule().Status.Conditions, agentorcav1alpha1.ScheduleConditionNotifyReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonChatAppUnavailable || !strings.Contains(cond.Message, "turned off") {
		t.Errorf("NotifyReady = %+v", cond)
	}
}

func TestNotifySlackWithoutChatAppsClaimsNothing(t *testing.T) {
	e, webhooks := notifyEnv(t, slackNotify()) // no e.r.Chat: no database
	run := e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, nil)
	e.reconcile()
	e.settle()
	var stored agentorcav1alpha1.AgentRun
	if err := e.cl.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: run}, &stored); err != nil {
		t.Fatal(err)
	}
	if v := stored.Annotations[schedule.AnnotationNotified]; v != "" || len(webhooks.all()) != 0 {
		t.Errorf("claim = %q, webhooks = %+v", v, webhooks.all())
	}
	cond := meta.FindStatusCondition(e.schedule().Status.Conditions, agentorcav1alpha1.ScheduleConditionNotifyReady)
	if cond == nil || cond.Reason != "ChatUnavailable" {
		t.Errorf("NotifyReady = %+v", cond)
	}
}

// The report through a chat app carries all of the run's output.
func TestNotifyThroughASlackAppSendsTheWholeOutput(t *testing.T) {
	e, _ := notifyEnv(t, slackNotify())
	chat := &fakeChat{}
	e.r.Chat = chat
	long := strings.Repeat("a line of the report\n", 400) + "THE LAST LINE" // about 8,400 characters
	e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, func(r *agentorcav1alpha1.AgentRun) { r.Status.Output = long })
	e.reconcile()
	e.settle()
	got := chat.all()
	if len(got) != 1 || !strings.Contains(got[0].text, "THE LAST LINE") {
		t.Fatalf("the end of the output was lost: %d posts", len(got))
	}
}

func TestNotifyThroughChatDirectMessageAndNonSlackKind(t *testing.T) {
	t.Run("chat DM posts via PostDirectToApp and claims dm destination", func(t *testing.T) {
		n := &agentorcav1alpha1.ScheduleNotify{
			Chat:          &agentorcav1alpha1.ScheduleChatTarget{Kind: chatKindSlack, App: testSchedChatApp, UserID: "U0123ABCD", UserName: "Ada"},
			On:            []string{"Succeeded"},
			IncludeOutput: true,
		}
		e, webhooks := notifyEnv(t, n)
		chat := &fakeChat{}
		e.r.Chat = chat
		run := e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, func(r *agentorcav1alpha1.AgentRun) {
			r.Status.Output = "dm report xoxb-the-bot-token-value"
		})
		e.reconcile()
		e.settle()
		posts := chat.all()
		if len(posts) != 1 || !posts[0].direct || posts[0].userID != "U0123ABCD" || posts[0].kind != chatKindSlack || posts[0].app != testSchedChatApp {
			t.Fatalf("posts = %+v", posts)
		}
		if strings.Contains(posts[0].text, "xoxb-the-bot-token-value") || !strings.Contains(posts[0].text, "dm report") {
			t.Errorf("unexpected DM text: %q", posts[0].text)
		}
		if len(webhooks.all()) != 0 {
			t.Errorf("unexpected webhook call: %+v", webhooks.all())
		}
		var stored agentorcav1alpha1.AgentRun
		if err := e.cl.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: run}, &stored); err != nil {
			t.Fatal(err)
		}
		if v := stored.Annotations[schedule.AnnotationNotified]; v != "slack:orca-bot/dm:U0123ABCD" {
			t.Errorf("claim = %q, want slack:orca-bot/dm:U0123ABCD", v)
		}
	})

	t.Run("chat DM app without DirectOpener sets NotifyReady false", func(t *testing.T) {
		n := &agentorcav1alpha1.ScheduleNotify{
			Chat: &agentorcav1alpha1.ScheduleChatTarget{Kind: "mattermost", App: "mm-bot", UserID: "u-42"},
			On:   []string{"Succeeded"},
		}
		e, _ := notifyEnv(t, n)
		chat := &fakeChat{directError: errors.New("mattermost apps cannot open direct messages")}
		e.r.Chat = chat
		e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, nil)
		e.reconcile()
		e.settle()
		if len(chat.all()) != 0 {
			t.Fatalf("posted despite CheckDirectApp refusal: %+v", chat.all())
		}
		cond := meta.FindStatusCondition(e.schedule().Status.Conditions, agentorcav1alpha1.ScheduleConditionNotifyReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonChatAppUnavailable || !strings.Contains(cond.Message, "cannot open direct messages") {
			t.Errorf("NotifyReady = %+v", cond)
		}
	})

	t.Run("chat non-slack channel target uses plain header and keeps kind", func(t *testing.T) {
		n := &agentorcav1alpha1.ScheduleNotify{
			Chat:          &agentorcav1alpha1.ScheduleChatTarget{Kind: "mattermost", App: "mm-bot", ChannelID: "ch-ops"},
			On:            []string{"Succeeded"},
			IncludeOutput: true,
		}
		e, _ := notifyEnv(t, n)
		chat := &fakeChat{}
		e.r.Chat = chat
		e.tickAndFinish(9, agentorcav1alpha1.AgentRunPhaseSucceeded, func(r *agentorcav1alpha1.AgentRun) {
			r.Status.Output = "hello mattermost"
		})
		e.reconcile()
		e.settle()
		posts := chat.all()
		if len(posts) != 1 || posts[0].direct || posts[0].kind != "mattermost" || posts[0].place != "ch-ops" {
			t.Fatalf("posts = %+v", posts)
		}
		if !strings.Contains(posts[0].text, "Link: ") || !strings.Contains(posts[0].text, "hello mattermost") {
			t.Errorf("text = %q", posts[0].text)
		}
	})
}
