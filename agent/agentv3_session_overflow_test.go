package agentv3

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"text/template"
	"time"

	"csust-got/agent/session"
	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

type agentSessionGateRepository struct {
	session.Repository
	resolves     atomic.Int32
	confirms     atomic.Int32
	releases     atomic.Int32
	resolveError error
	confirmError error
	releaseError error
	onConfirm    func()
	onRelease    func()
	released     chan struct{}
}

func (r *agentSessionGateRepository) ResolveAndPin(ctx context.Context, selection session.Selection, token string, duration time.Duration) (session.Pinned, error) {
	r.resolves.Add(1)
	if r.resolveError != nil {
		return session.Pinned{}, r.resolveError
	}
	return r.Repository.ResolveAndPin(ctx, selection, token, duration)
}

func (r *agentSessionGateRepository) ConfirmLoaded(ctx context.Context, scope session.Scope, lease session.Lease, duration time.Duration) (string, error) {
	r.confirms.Add(1)
	if r.onConfirm != nil {
		r.onConfirm()
	}
	if r.confirmError != nil {
		return "", r.confirmError
	}
	return r.Repository.ConfirmLoaded(ctx, scope, lease, duration)
}

func (r *agentSessionGateRepository) Release(ctx context.Context, scope session.Scope, lease session.Lease) error {
	r.releases.Add(1)
	err := errors.Join(r.Repository.Release(ctx, scope, lease), r.releaseError)
	if r.onRelease != nil {
		r.onRelease()
	}
	select {
	case r.released <- struct{}{}:
	default:
	}
	return err
}

func installAgentSessionGate(t *testing.T, f *agentSessionFixture, options session.Options) *agentSessionGateRepository {
	t.Helper()
	require.NoError(t, f.service.Close())
	files, err := session.NewFileStore(f.directory)
	require.NoError(t, err)
	repo := &agentSessionGateRepository{Repository: f.repo, released: make(chan struct{}, 8)}
	f.service, err = session.NewService(repo, files, options)
	require.NoError(t, err)
	f.files = files
	done := make(chan struct{})
	close(done)
	agentSessionService.Store(&agentV3SessionService{service: f.service, cancel: func() {}, done: done})
	return repo
}

func seedAgentSession(t *testing.T, f *agentSessionFixture, cfg *config.AgentConfig, id int, messages []*schema.Message, parent *session.LoadedParent) session.Node {
	t.Helper()
	runID, err := session.NewID()
	require.NoError(t, err)
	node, err := f.service.Commit(t.Context(), session.CommitRequest{
		Scope: f.scope(), Agent: cfg.Name, RunID: runID, Parent: parent,
		Capture: session.TurnCapture{Complete: true, Delta: session.History(messages...)},
		Receipt: session.DeliveryReceipt{MessageIDs: []int{id}},
	})
	require.NoError(t, err)
	return node
}

type agentSessionAllRepliesProof struct{}

func (agentSessionAllRepliesProof) ContainsReplyMessageID(int) bool { return true }

func TestAgentV3SessionDefaultOverflowExactBoundary(t *testing.T) {
	for _, tokens := range []int64{200000, 200001} {
		t.Run(strconv.FormatInt(tokens, 10), func(t *testing.T) {
			f := newAgentSessionFixture(t)
			cfg := &config.AgentConfig{Name: "boundary", ContextMode: "reply_chain"}
			mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("FINAL", nil)}}}}
			compiled := f.compile(t, cfg, mdl, lookupTool{})
			current := sessionMessage(1100, 8, 60, "CURRENT")
			current.ReplyTo = sessionMessage(50, 7, 0, "FALLBACK_TARGET")
			tc := &TurnContext{Bot: f.bot, BotUser: f.bot.Me, Config: cfg, Message: current, ChatID: -100, Trigger: &config.AgentTrigger{Reply: true}}
			commonMessages, err := prepareAgentV3Turn(WithTurnContext(t.Context(), tc), compiled, tc, nil)
			require.NoError(t, err)
			replay := []*schema.Message{schema.UserMessage("AAAA"), schema.AssistantMessage("OLD", nil)}
			prepared, err := buildAgentV3LoadedInput(compiled, tc, commonMessages[:1:1], replay, agentSessionAllRepliesProof{})
			require.NoError(t, err)
			estimate, err := compiled.Agent.estimateSessionContext(WithTurnContext(t.Context(), tc), prepared.messages, math.MaxInt64)
			require.NoError(t, err)
			replay[0].Content = strings.Repeat("A", int(tokens-estimate.Tokens+1)*4)
			prepared, err = buildAgentV3LoadedInput(compiled, tc, commonMessages[:1:1], replay, agentSessionAllRepliesProof{})
			require.NoError(t, err)
			exact, err := compiled.Agent.estimateSessionContext(WithTurnContext(t.Context(), tc), prepared.messages, math.MaxInt64)
			require.NoError(t, err)
			require.Equal(t, tokens, exact.Tokens)
			root := seedAgentSession(t, f, cfg, 50, replay, nil)
			before := f.archive(t, root)
			repo := installAgentSessionGate(t, f, session.Options{})
			var parent *session.LoadedParent
			mdl.before = func(ctx context.Context, _ []*schema.Message) error {
				parent = GetTurnContext(ctx).Session.parent
				return nil
			}
			id := f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
			node := f.node(t, id)
			require.Equal(t, before, f.archive(t, root))
			require.Equal(t, root, f.node(t, 50))
			if tokens == 200000 {
				require.NotNil(t, parent)
				require.Equal(t, &root.Ref, node.Parent)
				require.EqualValues(t, 1, repo.confirms.Load())
			} else {
				require.Nil(t, parent)
				require.Nil(t, node.Parent)
				require.NotEqual(t, root.Ref.DAGID, node.Ref.DAGID)
				require.Zero(t, repo.confirms.Load())
				require.EqualValues(t, 1, repo.releases.Load())
				require.Contains(t, replySessionSchemaText(sessionRecordMessages(f.archive(t, node).Bootstrap)), "FALLBACK_TARGET")
			}
			require.Len(t, mdl.capturedInputs(), 1)
			require.Same(t, tc.Message.ReplyTo, current.ReplyTo)
		})
	}
}

func TestAgentV3SessionOverflowOriginalModeAndSaveSwitch(t *testing.T) {
	for _, mode := range []string{"chat", "reply_chain"} {
		for _, save := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/save=%t", mode, save), func(t *testing.T) {
				f := newAgentSessionFixture(t)
				cfg := &config.AgentConfig{Name: "rebuild", ContextMode: mode, Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}}
				mdl := &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("FINAL", nil)}}}
				f.compile(t, cfg, mdl)
				root := seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage(strings.Repeat("OLD_SESSION", 1000)), schema.AssistantMessage("OLD_FINAL", nil)}, nil)
				config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 1
				scope := orm.AgentV3Scope{Bot: f.scope().Bot, Platform: agentV3Platform, ChatID: -100}
				require.NoError(t, orm.AgentV3UpdateSummary(t.Context(), scope, 80, time.Hour, func([]orm.AgentV3Turn, *orm.AgentV3Summary) (*orm.AgentV3Summary, error) {
					return &orm.AgentV3Summary{Content: "ORIGINAL_SUMMARY"}, nil
				}))
				require.NoError(t, orm.AgentV3AppendTurnPair(t.Context(), scope, orm.AgentV3Turn{Role: "user", Content: "ORIGINAL_RAW"}, orm.AgentV3Turn{Role: "assistant", Content: "ORIGINAL_ASSISTANT"}, 12, time.Hour))
				repo := installAgentSessionGate(t, f, session.Options{})
				current := sessionMessage(1100, 8, 60, "CURRENT")
				current.ReplyTo = sessionMessage(50, 7, 0, "DIRECT_TARGET")
				originalReply := current.ReplyTo
				id := f.chat(t, cfg, current, nil)
				require.Same(t, originalReply, current.ReplyTo)
				require.EqualValues(t, 1, repo.resolves.Load())
				require.Zero(t, repo.confirms.Load())
				require.EqualValues(t, 1, repo.releases.Load())
				input := replySessionSchemaText(mdl.capturedInputs()[0])
				if mode == "chat" {
					require.Contains(t, input, "ORIGINAL_SUMMARY")
					require.Contains(t, input, "ORIGINAL_RAW")
				} else {
					require.NotContains(t, input, "ORIGINAL_SUMMARY")
					require.NotContains(t, input, "ORIGINAL_RAW")
					require.Contains(t, input, "DIRECT_TARGET")
				}
				require.Len(t, mdl.capturedInputs(), 1)
				if save {
					node := f.node(t, id)
					require.Nil(t, node.Parent)
					require.NotEqual(t, root.Ref.DAGID, node.Ref.DAGID)
					require.NotEmpty(t, f.archive(t, node).Bootstrap)
				} else {
					_, err := f.service.Load(t.Context(), session.Selection{Scope: f.scope(), Mode: session.SelectReply, ReplyMessageID: id})
					require.ErrorIs(t, err, session.ErrMiss)
				}
			})
		}
	}
}

func TestAgentV3SessionLoadOnlyTTLRefreshDependsOnAcceptance(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			f := newAgentSessionFixture(t)
			now := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
			f.mini.SetTime(now)
			save := false
			cfg := &config.AgentConfig{Name: "idle", ContextMode: "reply_chain", Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}}
			f.compile(t, cfg, &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}})
			root := seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage(strings.Repeat("A", 1000)), schema.AssistantMessage("old", nil)}, nil)
			repo := installAgentSessionGate(t, f, session.Options{TTL: time.Hour})
			if !accepted {
				config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 10
			}
			f.mini.SetTime(now.Add(59 * time.Minute))
			id := f.chat(t, cfg, sessionMessage(1100, 8, 60, "current"), nil)
			_, err := f.service.Load(t.Context(), session.Selection{Scope: f.scope(), Mode: session.SelectReply, ReplyMessageID: id})
			require.ErrorIs(t, err, session.ErrMiss)
			f.mini.SetTime(now.Add(61 * time.Minute))
			require.NoError(t, f.service.Collect(t.Context()))
			publication, err := f.repo.GetPublication(t.Context(), f.scope(), root.RunID)
			require.NoError(t, err)
			if accepted {
				require.EqualValues(t, 1, repo.confirms.Load())
				require.NotNil(t, publication)
			} else {
				require.Zero(t, repo.confirms.Load())
				require.EqualValues(t, 1, repo.releases.Load())
				require.Nil(t, publication)
			}
		})
	}
}

func TestAgentV3SessionConfirmAndEstimateFailureFallbackPreservesReply(t *testing.T) {
	for _, cause := range []string{"fence", "unknown-part"} {
		t.Run(cause, func(t *testing.T) {
			f := newAgentSessionFixture(t)
			cfg := &config.AgentConfig{Name: "fallback", ContextMode: "reply_chain", Session: config.AgentSessionConfig{LoadContext: true}}
			mdl := &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}
			f.compile(t, cfg, mdl)
			seedMsg := schema.UserMessage("CANDIDATE_ONLY")
			if cause == "unknown-part" {
				seedMsg = &schema.Message{Role: schema.User, UserInputMultiContent: []schema.MessageInputPart{{Type: "unknown-part"}}}
			}
			root := seedAgentSession(t, f, cfg, 50, []*schema.Message{seedMsg, schema.AssistantMessage("old", nil)}, nil)
			repo := installAgentSessionGate(t, f, session.Options{})
			if cause == "fence" {
				repo.confirmError = session.ErrFence
			}
			current := sessionMessage(1100, 8, 60, "current")
			current.ReplyTo = sessionMessage(50, 7, 0, "FALLBACK_QUOTE")
			original := current.ReplyTo
			id := f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
			node := f.node(t, id)
			require.Nil(t, node.Parent)
			require.NotEqual(t, root.Ref.DAGID, node.Ref.DAGID)
			text := replySessionSchemaText(mdl.capturedInputs()[0])
			require.NotContains(t, text, "CANDIDATE_ONLY")
			require.Contains(t, text, "FALLBACK_QUOTE")
			require.Same(t, original, current.ReplyTo)
			require.EqualValues(t, 1, repo.releases.Load())
		})
	}
}

func TestAgentV3SessionDisabledOverridesActualReply(t *testing.T) {
	f := newAgentSessionFixture(t)
	enabled := false
	config.BotConfig.AgentV3.Session.Enable = &enabled
	cfg := &config.AgentConfig{Name: "disabled", ContextMode: "reply_chain"}
	mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}}
	f.compile(t, cfg, mdl)
	mdl.before = func(ctx context.Context, _ []*schema.Message) error {
		require.Nil(t, GetTurnContext(ctx).Session.capture)
		require.Nil(t, GetTurnContext(ctx).Session.parent)
		return nil
	}
	current := sessionMessage(1100, 8, 60, "current")
	current.ReplyTo = sessionMessage(50, 7, 0, "old")
	f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
	scopes, err := f.repo.Scopes(t.Context())
	require.NoError(t, err)
	require.Empty(t, scopes)
}

func TestAgentV3SessionCanceledCallbackReleasesPinWithoutConfirming(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "cancel-cb", ContextMode: "reply_chain", Session: config.AgentSessionConfig{LoadContext: true}, Features: config.FeatureSetting{Image: true}}
	compiled := f.compile(t, cfg, &scriptedToolModel{})
	cfg.Model.Features.Image = true
	seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stubPhotoEncoder(t, func(tc *TurnContext, _ *tb.Photo) (string, error) {
		cancel()
		<-tc.V3.renderCtx.Done()
		return "", tc.V3.renderCtx.Err()
	})
	current := sessionMessage(1100, 8, 60, "current")
	current.Photo = &tb.Photo{File: tb.File{FileID: "photo"}}
	tc := &TurnContext{Bot: f.bot, BotUser: f.bot.Me, Message: current, ChatID: -100, Config: cfg}
	setupAgentV3SessionTurn(tc)
	_, err := prepareAgentV3Turn(WithTurnContext(ctx, tc), compiled, tc, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, repo.confirms.Load())
	require.EqualValues(t, 1, repo.releases.Load())
	require.Nil(t, tc.Session.parent)
}

func TestAgentV3SessionBranchReplaysAdditionAndRebuildsDateTimeFrame(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "frames", ContextMode: "reply_chain"}
	mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("first", nil)}, {schema.AssistantMessage("branch", nil)}}}}
	compiled := f.compile(t, cfg, mdl)
	compiled.PromptTemplate = template.Must(template.New("addition").Parse("OLD_TEMPLATE {{.DateTime}}"))
	first := f.chat(t, cfg, sessionMessage(1100, 7, 0, "<datetime>REAL_USER</datetime>"), nil)
	root := f.node(t, first)
	archive := f.archive(t, root)
	require.Len(t, archive.Frame, 1)
	require.Equal(t, schema.System, archive.Frame[0].Message.Role)
	require.Contains(t, replySessionSchemaText(sessionRecordMessages(archive.Delta)), "OLD_TEMPLATE")

	var currentDateTime string
	mdl.before = func(ctx context.Context, _ []*schema.Message) error {
		currentDateTime = GetTurnContext(ctx).V3.frameTime.Format("2006-01-02 15:04:05")
		return nil
	}
	compiled.PromptTemplate = template.Must(template.New("addition").Parse("NEW_TEMPLATE {{.DateTime}}"))
	current := sessionMessage(1200, 8, 60, "branch input")
	current.ReplyTo = &tb.Message{ID: first, Chat: current.Chat}
	second := f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
	branchInput := replySessionSchemaText(mdl.capturedInputs()[1])
	require.Contains(t, branchInput, "OLD_TEMPLATE")
	require.Contains(t, branchInput, "NEW_TEMPLATE")
	require.Contains(t, branchInput, currentDateTime)
	require.Contains(t, branchInput, "REAL_USER")
	require.Equal(t, archive, f.archive(t, root))
	require.Equal(t, &root.Ref, f.node(t, second).Parent)
}

func TestAgentV3SessionExternalSiblingQuoteIsDirectAndImmutable(t *testing.T) {
	for _, mode := range []string{"chat", "reply_chain"} {
		for _, interpolates := range []bool{false, true} {
			if mode == "reply_chain" && interpolates {
				continue
			}
			t.Run(fmt.Sprintf("%s/templateQuote=%t", mode, interpolates), func(t *testing.T) {
				f := newAgentSessionFixture(t)
				save := false
				cfg := &config.AgentConfig{Name: "quote", ContextMode: mode, Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true}, Features: config.FeatureSetting{Image: true}}
				mdl := &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}
				compiled := f.compile(t, cfg, mdl)
				cfg.Model.Features.Image = true
				if interpolates {
					compiled.PromptTemplate = template.Must(template.New("prompt").Parse("{{.Input}} {{.ReplyToXml}}"))
				}
				seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("ROOT"), schema.AssistantMessage("root answer", nil)}, nil)
				loaded, err := f.service.Load(t.Context(), session.Selection{Scope: f.scope(), Mode: session.SelectReply, ReplyMessageID: 50})
				require.NoError(t, err)
				seedAgentSession(t, f, cfg, 60, []*schema.Message{schema.UserMessage("SIBLING_SESSION_DO_NOT_REPLAY"), schema.AssistantMessage("sibling answer", nil)}, loaded.Parent)
				seedAgentSession(t, f, cfg, 70, []*schema.Message{schema.UserMessage("SELECTED_BRANCH"), schema.AssistantMessage("selected answer", nil)}, loaded.Parent)
				require.NoError(t, loaded.Parent.Close())
				var photos []string
				stubPhotoEncoder(t, func(_ *TurnContext, p *tb.Photo) (string, error) {
					photos = append(photos, p.FileID)
					return "data:image/jpeg;base64,aA==", nil
				})
				current := sessionMessage(1100, 8, 60, "CURRENT")
				target := sessionMessage(60, 7, 0, "")
				target.Caption = "LINK quoted caption"
				target.CaptionEntities = tb.Entities{{Type: tb.EntityTextLink, Offset: 0, Length: 4, URL: "https://example.com/quoted"}}
				target.Photo = &tb.Photo{File: tb.File{FileID: "quote-photo"}}
				target.AlbumID = "quote-album"
				siblingPhoto := sessionMessage(61, 7, 0, "")
				siblingPhoto.AlbumID = target.AlbumID
				siblingPhoto.Photo = &tb.Photo{File: tb.File{FileID: "do-not-expand-quoted-album"}}
				require.NoError(t, orm.SetMessage(siblingPhoto))
				target.ReplyTo = sessionMessage(40, 9, 0, "SIDE_BRANCH_ANCESTOR_DO_NOT_RECURSE")
				current.ReplyTo = target
				f.chat(t, cfg, current, nil)
				input := replySessionSchemaText(mdl.capturedInputs()[0])
				require.Contains(t, input, "SELECTED_BRANCH")
				require.Contains(t, input, "quoted caption")
				require.Contains(t, input, "https://example.com/quoted")
				require.NotContains(t, input, "SIBLING_SESSION_DO_NOT_REPLAY")
				require.NotContains(t, input, "SIDE_BRANCH_ANCESTOR_DO_NOT_RECURSE")
				quoteTag := "<reply_to_message "
				if mode == "reply_chain" {
					quoteTag = "<current_user_quote>"
				}
				require.Equal(t, 1, strings.Count(input, quoteTag))
				for _, message := range mdl.capturedInputs()[0] {
					if strings.Contains(replySessionSchemaText([]*schema.Message{message}), quoteTag) {
						require.Equal(t, schema.User, message.Role)
					}
				}
				require.Equal(t, []string{"quote-photo"}, photos)
				require.Same(t, target, current.ReplyTo)
			})
		}
	}
}

func TestAgentV3SessionCrossChatReplyCannotSelectMatchingLocalID(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "cross-chat", ContextMode: "reply_chain"}
	mdl := &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}
	f.compile(t, cfg, mdl)
	seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("LOCAL_SESSION_NOT_SELECTED"), schema.AssistantMessage("old", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	current := sessionMessage(1100, 8, 60, "current")
	current.ReplyTo = sessionMessage(50, 7, 0, "CROSS_CHAT_QUOTE_NOT_IMPORTED")
	current.ReplyTo.Chat.ID = -200
	original := current.ReplyTo
	id := f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
	require.Zero(t, repo.confirms.Load())
	require.Nil(t, f.node(t, id).Parent)
	text := replySessionSchemaText(mdl.capturedInputs()[0])
	require.NotContains(t, text, "LOCAL_SESSION_NOT_SELECTED")
	require.NotContains(t, text, "CROSS_CHAT_QUOTE_NOT_IMPORTED")
	require.Same(t, original, current.ReplyTo)
}

func TestAgentV3SessionConfirmedInputReusesMeasuredRendering(t *testing.T) {
	f := newAgentSessionFixture(t)
	cfg := &config.AgentConfig{Name: "reuse", ContextMode: "reply_chain", Session: config.AgentSessionConfig{LoadContext: true}, Features: config.FeatureSetting{Image: true}}
	mdl := &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}
	compiled := f.compile(t, cfg, mdl, lookupTool{})
	cfg.Model.Features.Image = true
	compiled.PromptTemplate = template.Must(template.New("addition").Parse("MEASURED_TEMPLATE {{.DateTime}}"))
	scope := orm.AgentV3Scope{Bot: f.scope().Bot, Platform: agentV3Platform, ChatID: -100}
	config.BotConfig.AgentV3.Memory.Enable = true
	config.BotConfig.AgentV3.ContextCache.Enable = true
	seedSessionMemory(t, scope, "MEASURED_DIRECTORY", "教室位置", "正文")
	seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("answer", nil)}, nil)
	repo := installAgentSessionGate(t, f, session.Options{})
	repo.onConfirm = func() {
		compiled.PromptTemplate = template.Must(template.New("addition").Parse("DO_NOT_RENDER_AFTER_CONFIRM"))
		seedSessionMemory(t, scope, "DO_NOT_READ_AFTER_CONFIRM", "场馆位置", "正文")
	}
	var encodes int
	stubPhotoEncoder(t, func(*TurnContext, *tb.Photo) (string, error) {
		encodes++
		return fmt.Sprintf("data:image/jpeg;base64,ENCODE%d", encodes), nil
	})
	current := sessionMessage(1100, 8, 60, "current")
	current.Photo = &tb.Photo{File: tb.File{FileID: "photo"}}
	id := f.chat(t, cfg, current, nil)
	require.Equal(t, 1, encodes)
	input := mdl.capturedInputs()[0]
	text := replySessionSchemaText(input)
	require.Contains(t, text, "MEASURED_TEMPLATE")
	require.Contains(t, text, "MEASURED_DIRECTORY")
	require.NotContains(t, text, "DO_NOT_RENDER_AFTER_CONFIRM")
	require.NotContains(t, text, "DO_NOT_READ_AFTER_CONFIRM")
	require.Equal(t, "data:image/jpeg;base64,ENCODE1", *input[len(input)-1].UserInputMultiContent[1].Image.URL)
	capture := f.archive(t, f.node(t, id))
	require.Len(t, capture.Frame, 2)
	require.Contains(t, capture.Frame[1].Message.Content, "MEASURED_DIRECTORY")
	require.EqualValues(t, 1, repo.confirms.Load())
}

func TestAgentV3SessionUsesAgentLimitOverGlobal(t *testing.T) {
	for _, agentLimit := range []int64{1, 200000} {
		t.Run(fmt.Sprintf("limit=%d", agentLimit), func(t *testing.T) {
			f := newAgentSessionFixture(t)
			save := false
			cfg := &config.AgentConfig{Name: "agent-limit", ContextMode: "reply_chain", Session: config.AgentSessionConfig{SaveContext: &save, LoadContext: true, ContextOverflow: config.AgentSessionContextOverflowConfig{MaxTokens: &agentLimit}}}
			mdl := &agentSessionModel{scriptedToolModel: &scriptedToolModel{turns: [][]*schema.Message{{schema.AssistantMessage("new", nil)}}}, before: func(ctx context.Context, _ []*schema.Message) error {
				if agentLimit == 1 {
					require.Nil(t, GetTurnContext(ctx).Session.parent)
				} else {
					require.NotNil(t, GetTurnContext(ctx).Session.parent)
				}
				return nil
			}}
			f.compile(t, cfg, mdl)
			cfg.Model.PromptLimit = 1
			if agentLimit == 1 {
				config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 200000
			} else {
				config.BotConfig.AgentV3.Session.ContextOverflow.MaxTokens = 1
			}
			seedAgentSession(t, f, cfg, 50, []*schema.Message{schema.UserMessage(strings.Repeat("old", 100)), schema.AssistantMessage("answer", nil)}, nil)
			repo := installAgentSessionGate(t, f, session.Options{})
			current := sessionMessage(1100, 7, 0, "current")
			current.ReplyTo = sessionMessage(50, 8, 0, "quoted")
			f.chat(t, cfg, current, &config.AgentTrigger{Reply: true})
			wantConfirms := int32(0)
			if agentLimit != 1 {
				wantConfirms = 1
			}
			require.Equal(t, wantConfirms, repo.confirms.Load())
			require.Len(t, mdl.capturedInputs(), 1)
		})
	}
}
