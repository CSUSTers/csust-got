package base

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"csust-got/config"
	"csust-got/log"
	"csust-got/orm"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v4"
)

func TestDecodeTextUTF16BEAndCodeBlockEscaping(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = origConfig })
	config.BotConfig = config.NewBotConfig()
	log.InitLogger()

	encoded, err := decodeText("utf8", "utf16be", "你好ABCD")
	require.NoError(t, err)
	require.NotEmpty(t, encoded)

	decoded, err := decodeText("utf16be", "utf8", encoded)
	require.NoError(t, err)
	require.Equal(t, "你好ABCD", decoded)

	hexEncoded, err := decodeText("utf16be", "hex", "Hi")
	require.NoError(t, err)
	require.Equal(t, "00480069", hexEncoded)

	fromHex, err := decodeText("hex", "utf16be", hexEncoded)
	require.NoError(t, err)
	require.Equal(t, "Hi", fromHex)

	require.Equal(t, `a_b-c.d*e\\f\`+"`"+`g`, escapeMdCodeBlockChars("a_b-c.d*e\\f`g"))
}

func TestSearchEngineAndHitokotoHTMLEscaping(t *testing.T) {
	raw := `<script>&"test"`
	require.Contains(t, google(raw), `&lt;script&gt;&amp;&#34;test&#34;</a>`)
	require.Contains(t, bing(raw), `&lt;script&gt;&amp;&#34;test&#34;</a>`)
	require.Contains(t, bilibili(raw), `&lt;script&gt;&amp;&#34;test&#34;</a>`)
	require.Contains(t, github(raw), `&lt;script&gt;&amp;&#34;test&#34;</a>`)
	require.Equal(t, `&lt;script&gt;&amp;&#34;test&#34;`, repeat(raw))

	resp := HitokotoResponse{
		Sentence: "a < b & c",
		Author:   "x<y>",
		From:     "src&1",
	}
	require.Equal(t, "a < b & c", resp.format(false))

	resp2 := HitokotoResponse{
		Sentence: "a < b & c",
		Author:   "x<y>",
		From:     "src&1",
	}
	require.Equal(t, "a &lt; b &amp; c by <em>x&lt;y&gt; 《src&amp;1》</em>", resp2.format(true))
}

func TestGetVoiceMetaVoiceDbAndFilterEscaping(t *testing.T) {
	origAlias := getVoiceAlias
	t.Cleanup(func() { getVoiceAlias = origAlias })

	emptyDb := NewVoiceDb(slices.Values([]*VoiceChip{}))
	populatedDb := NewVoiceDb(slices.Values([]*VoiceChip{
		{Ch: "alice", Text: "hi", FullPath: "audio/hi.ogg"},
	}))

	getVoiceAlias = map[string]*VoiceConfigNDb{
		"empty": {
			IndexConfig: &config.IndexConfig{Name: "Empty", VoiceBaseUrl: "https://cdn.example.com/"},
			VoiceDb:     emptyDb,
		},
		"ok": {
			IndexConfig: &config.IndexConfig{Name: "Game", Alias: []string{"ok"}, VoiceBaseUrl: "https://cdn.example.com/voices"},
			VoiceDb:     populatedDb,
		},
	}

	_, err := getVoiceMeta("empty", &GetVoiceQuery{})
	require.ErrorIs(t, err, ErrNoAudioFound)

	_, err = getVoiceMeta("ok", &GetVoiceQuery{Character: "missing"})
	require.ErrorIs(t, err, ErrNoAudioFound)

	meta, err := getVoiceMeta("ok", &GetVoiceQuery{Character: "alice"})
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.com/voices/audio/hi.ogg", meta.Url)

	_, _, err = getVoiceMetaFromIndexes([]*VoiceConfigNDb{
		{IndexConfig: &config.IndexConfig{Name: "NoAlias", IndexUid: "uid1"}},
	}, &GetVoiceQuery{Text: "hello"}, false)
	require.ErrorIs(t, err, ErrNoAudioFound)

	require.Equal(t, `ch = 'a\'b\\c'`, buildVoiceCharacterFilter(`a'b\c`))
	require.Equal(t, `ch STARTS WITH 'a\'b'`, buildVoiceCharacterFilter(`a'b*`))
	require.Equal(t, `ch CONTAINS 'a\'b'`, buildVoiceCharacterFilter(`*a'b`))
}

func TestComputeSasEmptyAndBounds(t *testing.T) {
	origConfig := config.BotConfig
	t.Cleanup(func() { config.BotConfig = origConfig })

	config.BotConfig = config.NewBotConfig()
	config.BotConfig.McConfig.Sacrifices = nil
	require.Equal(t, 0, computeSas(0))

	config.BotConfig.McConfig.Sacrifices = []int{10, 20}
	require.Equal(t, 10, computeSas(-1))
	require.Equal(t, 10, computeSas(0))
	require.Equal(t, 20, computeSas(5))
}

func TestStickerPathSafetyAndFFmpegSpecs(t *testing.T) {
	dir := t.TempDir()
	_, err := safeJoinTempDir(dir, "../escape.png")
	require.ErrorIs(t, err, errInvalidStickerPath)
	_, err = safeJoinTempDir(dir, "sub/file.png")
	require.ErrorIs(t, err, errInvalidStickerPath)
	joined, err := safeJoinTempDir(dir, "ok_001.png")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "ok_001.png"), joined)

	_, apngArgs, err := videoStickerConvSpec("apng")
	require.NoError(t, err)
	require.Equal(t, "0", apngArgs[0]["plays"])
	require.NotContains(t, apngArgs[0], "loop")

	_, webpArgs, err := videoStickerConvSpec("webp")
	require.NoError(t, err)
	require.Equal(t, "0", webpArgs[0]["loop"])
	require.NotContains(t, webpArgs[0], "plays")
}

func TestGetFileCacheKeysVideoAndMixedPacks(t *testing.T) {
	videoSet := &tb.StickerSet{Name: "vidpack", Stickers: []tb.Sticker{{Video: true}}}
	kGif, err := getFileCacheKeys(videoSet, &stickerOpts{Pack: true, Vf: "gif"})
	require.NoError(t, err)
	kGifFmt, err := getFileCacheKeys(videoSet, &stickerOpts{Pack: true, Format: "gif"})
	require.NoError(t, err)
	kMp4, err := getFileCacheKeys(videoSet, &stickerOpts{Pack: true, Vf: "mp4"})
	require.NoError(t, err)
	kWebm, err := getFileCacheKeys(videoSet, &stickerOpts{Pack: true, Vf: "webm"})
	require.NoError(t, err)
	require.Equal(t, kGif, kGifFmt)
	require.NotEqual(t, kGif, kMp4)
	require.NotEqual(t, kMp4, kWebm)
	require.NotEqual(t, kGif, kWebm)

	mixedSet := &tb.StickerSet{Name: "mixpack", Stickers: []tb.Sticker{{Video: true}, {Video: false}}}
	kMix1, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Vf: "gif", Sf: "png"})
	require.NoError(t, err)
	kMix2, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Vf: "mp4", Sf: "png"})
	require.NoError(t, err)
	kMix3, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Vf: "gif", Sf: "jpg"})
	require.NoError(t, err)
	require.NotEqual(t, kMix1, kMix2)
	require.NotEqual(t, kMix1, kMix3)

	kMixFmtGif, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Format: "gif"})
	require.NoError(t, err)
	kMixFmtPng, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Format: "png"})
	require.NoError(t, err)
	kMixFmtEmpty, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true})
	require.NoError(t, err)
	kMixExplicitGif, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Vf: "gif", Sf: "gif"})
	require.NoError(t, err)
	kMixExplicitPng, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Vf: "png", Sf: "png"})
	require.NoError(t, err)
	kMixPartialOverride, err := getFileCacheKeys(mixedSet, &stickerOpts{Pack: true, Format: "png", Vf: "gif"})
	require.NoError(t, err)
	require.Equal(t, kMixExplicitGif, kMixFmtGif)
	require.Equal(t, kMixExplicitPng, kMixFmtPng)
	require.Equal(t, kMix1, kMixPartialOverride)
	require.NotEqual(t, kMixFmtGif, kMixFmtPng)
	require.NotEqual(t, kMixFmtGif, kMixFmtEmpty)
	require.NotEqual(t, kMixFmtPng, kMixFmtEmpty)
	staticSet := &tb.StickerSet{Name: mixedSet.Name, Stickers: []tb.Sticker{{}}}
	legacyDefault, err := getFileCacheKeys(staticSet, &stickerOpts{Pack: true})
	require.NoError(t, err)
	require.NotEqual(t, legacyDefault, kMixFmtEmpty)
}

func TestStickerPackIgnoresLegacyVideoCache(t *testing.T) {
	redis := miniredis.RunT(t)
	old := config.BotConfig
	config.BotConfig = config.NewBotConfig()
	config.BotConfig.RedisConfig.RedisAddr = redis.Addr()
	orm.InitRedis()
	t.Cleanup(func() {
		_ = orm.Close()
		config.BotConfig = old
	})

	// The legacy key used only the static format, even for a video converted to MP4.
	set := &tb.StickerSet{Name: "vidpack", Stickers: []tb.Sticker{{}}}
	legacy, err := getFileCacheKeys(set, &stickerOpts{Pack: true, Format: "gif", Vf: "mp4"})
	require.NoError(t, err)
	require.NoError(t, orm.SetFileCache(legacy, &orm.FileCache{FileId: "old-mp4"}, time.Hour))
	set.Stickers[0].Video = true
	opts := &stickerOpts{Pack: true, Vf: "gif"}
	keys, err := getFileCacheKeys(set, opts)
	require.NoError(t, err)
	cached, err := orm.GetFileCache(keys)
	require.NoError(t, err)
	require.Nil(t, cached)
	require.NoError(t, orm.SetFileCache(keys, &orm.FileCache{FileId: "new-gif"}, time.Hour))

	var sent struct{ Document string }
	mux := http.NewServeMux()
	mux.HandleFunc("/botfixture/getStickerSet", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"name":"vidpack","stickers":[{"is_video":true}]}}`)
	})
	mux.HandleFunc("/botfixture/sendDocument", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":2}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	bot, err := tb.NewBot(tb.Settings{Offline: true, Token: "fixture", URL: server.URL})
	require.NoError(t, err)
	ctx := bot.NewContext(tb.Update{Message: &tb.Message{ID: 1, Chat: &tb.Chat{ID: 42}}})
	require.NoError(t, sendStickerPack(ctx, &tb.Sticker{SetName: set.Name}, opts))
	require.Equal(t, "new-gif", sent.Document)
}

func TestGetVoiceFilterPercentInjectionAndQuotes(t *testing.T) {
	baseFilter := buildVoiceCharacterFilter("100%s")
	got := buildVoiceRandomPrefixFilter(baseFilter, "af")
	require.Equal(t, "(ch = '100%s') AND (id STARTS WITH 'af')", got)

	q := parseQueryText(`ch="派蒙" i="原神" 紧急食品`)
	require.Equal(t, "派蒙", q.Character)
	require.Equal(t, "原神", q.Index)
	require.Equal(t, "紧急食品", q.Text)
}

func TestHitokotoFilterDecodeErrorAndTimeTaskMention(t *testing.T) {
	u := HitokotoArg("-iA z!l").toURL()
	require.Equal(t, []string{"i", "a", "l"}, u.Query()["c"])

	_, err := decodeText("gbk", "utf8", "hello😀")
	require.Error(t, err)

	require.Equal(t, "@alice", formatTimeTaskMention(&tb.Chat{Username: "alice"}, 123, ""))
	require.Equal(t, `<a href="tg://user?id=123">A &lt;B&gt;</a>`,
		formatTimeTaskMention(&tb.Chat{FirstName: "A", LastName: "<B>"}, 123, ""))
	require.Equal(t, `<a href="tg://user?id=123">123</a>`, formatTimeTaskMention(nil, 123, ""))
}
