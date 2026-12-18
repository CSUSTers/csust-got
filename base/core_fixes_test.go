package base

import (
	"path/filepath"
	"slices"
	"testing"

	"csust-got/config"
	"csust-got/log"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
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

func TestStickerValidationPathSafetyAndFFmpegSpecs(t *testing.T) {
	ok, _, _ := normalizeParams("f", "../../etc/passwd")
	require.False(t, ok)
	ok, k, v := normalizeParams("f", "PNG")
	require.True(t, ok)
	require.Equal(t, "format", k)
	require.Equal(t, "png", v)

	opt := defaultOptsWithConfig(map[string]string{
		"format":        "../../etc/passwd",
		"stickerformat": "PNG",
	})
	require.Empty(t, opt.Format)
	require.Equal(t, "png", opt.StickerFormat())

	require.Equal(t, defaultStickerStem, sanitizeFilenameStem("", defaultStickerStem))
	require.Equal(t, defaultStickerStem, sanitizeFilenameStem("...", defaultStickerStem))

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

	_, _, err = videoStickerConvSpec("jpg")
	require.ErrorIs(t, err, errUnsupportedVideoFormat)
}

func TestGetVoiceFilterPercentInjectionQuotesAndHexCharset(t *testing.T) {
	baseFilter := buildVoiceCharacterFilter("100%s")
	got := buildVoiceRandomPrefixFilter(baseFilter, "af")
	require.Equal(t, "(ch = '100%s') AND (id STARTS WITH 'af')", got)

	q := parseQueryText(`ch="派蒙" i="原神" 紧急食品`)
	require.Equal(t, "派蒙", q.Character)
	require.Equal(t, "原神", q.Index)
	require.Equal(t, "紧急食品", q.Text)

	require.Contains(t, idChars, 'f')
	require.Len(t, lo.NumbersCharset, 10)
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
