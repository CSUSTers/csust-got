package base

import (
	"bufio"
	"cmp"
	"context"
	"csust-got/config"
	"csust-got/entities"
	"csust-got/log"
	"csust-got/util"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"iter"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/meilisearch/meilisearch-go"
	"github.com/samber/lo"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v4"
)

// GetVoiceQuery is query of get voice
type GetVoiceQuery struct {
	Index     string
	Character string

	Text string
}

// VoiceChip is voice chip
type VoiceChip struct {
	Ch       string `json:"ch" mapstructure:"ch"`
	Text     string `json:"text" mapstructure:"text"`
	FullPath string `json:"full_path" mapstructure:"full_path"`
	File     string `json:"file" mapstructure:"file"`

	Url string
}

// GetVoiceResult is result of meilisearch
type GetVoiceResult struct {
	VoiceChip `mapstructure:",squash"`

	RankingScore float64 `json:"_rankingScore" mapstructure:"_rankingScore"`
}

// VoiceConfigNDb combines [`IndexConfig`] and [`VoiceDb`]
type VoiceConfigNDb struct {
	*config.IndexConfig

	*VoiceDb
}

var getVoiceAlias map[string]*VoiceConfigNDb
var getVoiceClient meilisearch.ServiceManager

// VoiceDb is get voice service database
type VoiceDb struct {
	ls []*VoiceChip

	index map[string][2]int
}

// NewVoiceDb returns a new [`VoiceDb`]
func NewVoiceDb(it iter.Seq[*VoiceChip]) *VoiceDb {
	db := VoiceDb{
		ls:    make([]*VoiceChip, 0, 1024),
		index: make(map[string][2]int),
	}

	db.ls = slices.SortedStableFunc(it, func(x, y *VoiceChip) int {
		return cmp.Compare(x.Ch, y.Ch)
	})
	db.ls = slices.Clip(db.ls)

	switch len(db.ls) {
	case 0:
	case 1:
		db.index[db.ls[0].Ch] = [...]int{0, 1}
	default:
		for i, v := range lo.Zip2(db.ls, db.ls[1:]) {
			x, y := v.Unpack()

			if idxT, ok := db.index[x.Ch]; ok {
				if y == nil || x.Ch != y.Ch {
					db.index[x.Ch] = [...]int{idxT[0], i + 1}
				}
			} else {
				db.index[x.Ch] = [...]int{i, i + 1}
			}
		}
	}
	// gob.NewEncoder(io.Discard).Encode(db)
	return &db
}

// RandomVoice returns a random voice
func (p *VoiceDb) RandomVoice() *VoiceChip {
	if len(p.ls) == 0 {
		return nil
	}
	return p.ls[rand.IntN(len(p.ls))]
}

// RandomVoiceByCh returns a random voice by character
func (p *VoiceDb) RandomVoiceByCh(ch string) *VoiceChip {
	if v, ok := p.index[ch]; ok {
		x, y := v[0], v[1]

		return p.ls[rand.N(y-x)+x]
	}
	return nil
}

// InitGetVoice init get voice service
func InitGetVoice() error {
	c := config.BotConfig.GetVoiceConfig

	if !c.Enable {
		return nil
	}

	getVoiceAlias = make(map[string]*VoiceConfigNDb)

	for _, index := range c.Indexes {
		n := &VoiceConfigNDb{
			IndexConfig: &index,
		}

		if index.Database != nil {
			t, file := index.Type, index.File

			fd, err := os.Open(file)
			if err != nil {
				log.Error("cannot open file", zap.String("file", file), zap.Error(err))
				return err
			}

			// 使用立即执行的匿名函数来处理文件，确保文件在处理完后关闭
			err = func() error {
				defer func() {
					if err := fd.Close(); err != nil {
						log.Error("failed to close file", zap.String("file", file), zap.Error(err))
					}
				}()

				var it iter.Seq[*VoiceChip]
				var scanErr error
				switch t {
				case "json":
					datas := []*VoiceChip{}
					de := json.NewDecoder(fd)
					err := de.Decode(&datas)
					if err != nil {
						log.Error("fail to decode json file", zap.String("file", file), zap.Error(err))
						return err
					}
					it = slices.Values(datas)
				case "jsonl", "ndjson":
					r := bufio.NewScanner(fd)
					it = func(yield func(*VoiceChip) bool) {
						for r.Scan() {
							s := strings.TrimSpace(r.Text())
							if s == "" {
								continue
							}
							v := &VoiceChip{}
							if err := json.Unmarshal([]byte(s), v); err != nil {
								log.Error("fail to decode json line", zap.String("s", s), zap.Error(err))
								scanErr = err
								return
							}
							if !yield(v) {
								return
							}
						}
						if err := r.Err(); err != nil {
							log.Error("fail to read file", zap.String("file", file), zap.Error(err))
							scanErr = err
						}
					}
				default:
					// nolint: err113
					return fmt.Errorf("not support type: %s", t)
				}
				n.VoiceDb = NewVoiceDb(it)
				return scanErr
			}()

			if err != nil {
				return err
			}
		}

		for _, alias := range index.Alias {
			getVoiceAlias[alias] = n
		}
	}
	getVoiceClient = getMeilisearchClient(c.Meili)

	return nil
}

const getVoiceHTTPTimeout = 15 * time.Second

func getMeilisearchClient(c *config.MeiliSearch) meilisearch.ServiceManager {
	host, apiKey := "", ""
	if c != nil {
		host, apiKey = c.Host, c.ApiKey
	}
	if host == "" && config.BotConfig != nil && config.BotConfig.MeiliConfig != nil {
		host = config.BotConfig.MeiliConfig.HostAddr
		if apiKey == "" {
			apiKey = config.BotConfig.MeiliConfig.ApiKey
		}
	}
	opts := []meilisearch.Option{
		meilisearch.WithCustomClient(&http.Client{Timeout: getVoiceHTTPTimeout}),
	}
	if apiKey != "" {
		opts = append(opts, meilisearch.WithAPIKey(apiKey))
	}
	return meilisearch.New(host, opts...)
}

func setSearchRequestHitsPerPage(searchOpt *meilisearch.SearchRequest, hitsPerPage int64) {
	field := reflect.ValueOf(searchOpt).Elem().FieldByName("HitsPerPage")
	if field.Kind() == reflect.Pointer {
		field.Set(reflect.ValueOf(&hitsPerPage))
		return
	}
	field.SetInt(hitsPerPage)
}

var (
	// ErrIndexNotFound for index not found
	ErrIndexNotFound = errors.New("index not found")

	// ErrNoAudioFound for no audio found
	ErrNoAudioFound = errors.New("no audio found")
)

var (
	voiceQueryArgPatt = regexp.MustCompile(`(?i)^(?:\s*(?P<arg>\S+=(?:[^"'\s]\S*|"[^"]*"|'[^']*'))\s*)`)
	idChars           = []rune("0123456789abcdef")
)

func buildVoiceRandomPrefixFilter(baseFilter, prefix string) string {
	idFilter := "id STARTS WITH '" + prefix + "'"
	if baseFilter != "" {
		return "(" + baseFilter + ") AND (" + idFilter + ")"
	}
	return idFilter
}

func escapeMeiliFilterValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

func buildVoiceCharacterFilter(ch string) string {
	if ch == "" {
		return ""
	}
	switch {
	case strings.HasSuffix(ch, "*") || strings.HasSuffix(ch, "%"):
		if s := ch[:len(ch)-1]; s != "" {
			return "ch STARTS WITH '" + escapeMeiliFilterValue(s) + "'"
		}
	case strings.HasPrefix(ch, "*") || strings.HasPrefix(ch, "%"):
		if s := ch[1:]; s != "" {
			return "ch CONTAINS '" + escapeMeiliFilterValue(s) + "'"
		}
	default:
		return "ch = '" + escapeMeiliFilterValue(ch) + "'"
	}
	return ""
}

func getVoiceMeta(indexName string, query *GetVoiceQuery) (ret *GetVoiceResult, err error) {
	if indexName == "" && query.Index != "" {
		indexName = query.Index
	}
	index, ok := getVoiceAlias[indexName]
	if !ok {
		return nil, ErrIndexNotFound
	}

	random := query.Text == ""
	filter := buildVoiceCharacterFilter(query.Character)
	searchOpt := &meilisearch.SearchRequest{
		Filter:                  filter,
		ShowMatchesPosition:     true,
		ShowRankingScore:        true,
		ShowRankingScoreDetails: true,
	}

	// nolint:nestif
	if random {
		if index.VoiceDb != nil {
			var chip *VoiceChip
			if query.Character != "" {
				chip = index.RandomVoiceByCh(query.Character)
			} else {
				chip = index.RandomVoice()
			}
			if chip == nil {
				return nil, ErrNoAudioFound
			}
			ret = &GetVoiceResult{VoiceChip: *chip}
		} else {
			idx := getVoiceClient.Index(index.IndexUid)
			ret = &GetVoiceResult{}

			var resp *meilisearch.SearchResponse
			for range 64 {
				prefix := lo.RandomString(2, idChars)

				searchOpt.Filter = buildVoiceRandomPrefixFilter(filter, prefix)

				searchOpt.Limit = 2000
				setSearchRequestHitsPerPage(searchOpt, 1)

				resp, err = idx.Search(context.Background(), query.Text, searchOpt)
				if err != nil {
					return nil, err
				}

				log.Debug("random get voice: checking",
					zap.Any("resp", resp))

				if resp.TotalHits > 0 {
					break
				}
			}

			if resp.TotalHits == 0 {
				searchOpt.Filter = filter
				resp, err = idx.Search(context.Background(), query.Text, searchOpt)
				if err != nil {
					return nil, err
				}
				if resp.TotalHits == 0 {
					return nil, ErrNoAudioFound
				}
			}

			setSearchRequestHitsPerPage(searchOpt, 1)
			searchOpt.Page = rand.N(resp.TotalHits) + 1
			resp, err = idx.Search(context.Background(), query.Text, searchOpt)
			if err != nil {
				return nil, err
			}
			if len(resp.Hits) == 0 {
				return nil, ErrNoAudioFound
			}
			log.Debug("random get voice",
				zap.Any("resp", resp))

			v := &GetVoiceResult{}
			err = mapstructure.Decode(resp.Hits[0], v)
			if err != nil {
				return nil, err
			}
			ret = v
		}
	} else {
		idx := getVoiceClient.Index(index.IndexUid)
		searchOpt.Limit = 2000
		setSearchRequestHitsPerPage(searchOpt, 2000)
		resp, err := idx.Search(context.Background(), query.Text, searchOpt)
		if err != nil {
			return nil, err
		}
		if len(resp.Hits) == 0 {
			return nil, ErrNoAudioFound
		}

		results := make([]*GetVoiceResult, 0, len(resp.Hits))
		err = mapstructure.Decode(resp.Hits, &results)
		if err != nil {
			return nil, err
		}
		res := lo.PartitionBy(results, func(v *GetVoiceResult) int {
			rank := int(math.Floor(v.RankingScore * 10000))
			switch {
			case rank >= 9999:
				return 9999
			case rank >= 9900:
				return 9900
			case rank >= 9000:
				return 9000
			default:
				return 0
			}
		})
		if len(res) > 0 && len(res[0]) > 0 {
			ret = res[0][rand.IntN(len(res[0]))]
		}
	}

	if ret != nil {
		ret.Url, err = url.JoinPath(index.VoiceBaseUrl, ret.FullPath)
	}

	return ret, err
}

func getVoiceMetaFromIndexes(indexes []*VoiceConfigNDb, q *GetVoiceQuery, random bool) (*GetVoiceResult, *VoiceConfigNDb, error) {
	if !random {
		var bestMatch *GetVoiceResult
		var bestMatchIndex *VoiceConfigNDb
		var bestScore float64

		for _, indexConfig := range indexes {
			if indexConfig.IndexUid == "" || len(indexConfig.Alias) == 0 {
				continue
			}

			result, err := getVoiceMeta(indexConfig.Alias[0], q)
			if err == nil && result != nil && result.RankingScore > bestScore {
				bestMatch = result
				bestMatchIndex = indexConfig
				bestScore = result.RankingScore
			}
		}

		if bestMatch == nil {
			return nil, nil, ErrNoAudioFound
		}
		return bestMatch, bestMatchIndex, nil
	}

	type R struct {
		ret *GetVoiceResult
		idx *VoiceConfigNDb
	}

	results := make([]R, 0, len(indexes))
	for _, indexConfig := range indexes {
		if indexConfig.IndexUid == "" || len(indexConfig.Alias) == 0 {
			continue
		}

		result, err := getVoiceMeta(indexConfig.Alias[0], q)
		if err != nil {
			log.Error("get voice meta error", zap.String("index", indexConfig.Name), zap.Error(err))
			continue
		}
		results = append(results, R{ret: result, idx: indexConfig})
	}

	if len(results) == 0 {
		return nil, nil, ErrNoAudioFound
	}
	i := rand.IntN(len(results))
	return results[i].ret, results[i].idx, nil
}

func getVoice(ctx tb.Context, index string, text string) error {
	q := parseQueryText(text)

	if index == "" && q.Index != "" {
		index = q.Index
	}

	if index != "" {
		meta, err := getVoiceMeta(index, q)
		if err != nil {
			return handleVoiceError(ctx, err, index)
		}

		gameName := getGameNameFromIndex(index)
		caption := formatVoiceCaption(gameName, meta.Ch, meta.Text)
		return sendVoiceMessage(ctx, meta.Url, caption)
	}

	meta, idx, err := getVoiceMetaFromIndexes(lo.UniqBy(lo.Values(getVoiceAlias), func(v *VoiceConfigNDb) string { return v.Name }), q, q.Text == "")
	if err != nil {
		return handleVoiceError(ctx, ErrNoAudioFound, "")
	}
	gameName := idx.Name
	caption := formatVoiceCaption(gameName, meta.Ch, meta.Text)
	return sendVoiceMessage(ctx, meta.Url, caption)
}

// GetVoice for get voice handle
func GetVoice(ctx tb.Context) error {
	if !config.BotConfig.Enable {
		return ctx.Reply("功能未启用")
	}

	message := ctx.Message()

	cmd, rest, err := entities.CommandTakeArgs(message, 1)
	if err != nil {
		return ctx.Reply("参数错误")
	}
	if cmd.Argc() == 0 {
		return getVoice(ctx, "", rest)
	}

	if _, ok := getVoiceAlias[cmd.Arg(0)]; ok {
		return getVoice(ctx, cmd.Arg(0), rest)
	}

	_, rest, err = entities.CommandTakeArgs(message, 0)
	if err != nil {
		return ctx.Reply("参数错误")
	}
	return getVoice(ctx, "", rest)
}

func formatVoiceCaption(gameName, characterName, text string) string {
	var gameTag string
	if gameName != "" {
		gameTag = "#" + html.EscapeString(strings.ReplaceAll(gameName, " ", "_"))
	}
	characterTag := "#" + html.EscapeString(strings.ReplaceAll(characterName, " ", "_"))

	blockquoteText := fmt.Sprintf("<blockquote expandable>%s</blockquote>", html.EscapeString(text))

	if gameTag != "" {
		return fmt.Sprintf("%s %s\n%s", gameTag, characterTag, blockquoteText)
	}
	return fmt.Sprintf("%s\n%s", characterTag, blockquoteText)
}

func getGameNameFromIndex(indexName string) string {
	indexConfig, ok := getVoiceAlias[indexName]
	if !ok || indexConfig.Name == "" {
		return ""
	}
	return indexConfig.Name
}

func sendVoiceMessage(ctx tb.Context, fileURL, caption string) error {
	return ctx.Send(&tb.Voice{
		File: tb.File{
			FileURL: fileURL,
		},
		Caption: caption,
	}, &tb.SendOptions{
		ParseMode: tb.ModeHTML,
	})
}

func handleVoiceError(ctx tb.Context, err error, indexName string) error {
	log.Error("fail to get voice meta", zap.String("index", indexName), zap.Error(err))

	gameName := getGameNameFromIndex(indexName)

	var errorMsg string
	switch {
	case errors.Is(err, ErrIndexNotFound):
		errorMsg = "未找到语音索引"
	case errors.Is(err, ErrNoAudioFound):
		errorMsg = "未找到匹配的语音"
	default:
		errorMsg = "连接语音API服务器失败"
	}

	if capturer, ok := ctx.(util.TextCapturer); ok {
		capturer.CaptureText(errorMsg)
		return err
	}

	var gameTag string
	if gameName != "" {
		gameTag = "#" + html.EscapeString(strings.ReplaceAll(gameName, " ", "_")) + " "
	}
	errorCaption := fmt.Sprintf("%s%s\n<blockquote expandable>…异常…</blockquote>\n%s",
		gameTag, "#异常", errorMsg)

	errAudio := config.BotConfig.ErrAudioUrl
	if errAudio != "" {
		if sendErr := sendVoiceMessage(ctx, errAudio, errorCaption); sendErr != nil {
			log.Error("failed to send error audio", zap.Error(sendErr))
		}
	} else {
		if _, sendErr := util.SendWithError(ctx, util.RawTgText(errorCaption), &tb.SendOptions{ParseMode: tb.ModeHTML}); sendErr != nil {
			log.Error("failed to send error message", zap.Error(sendErr))
		}
	}
	return err
}

func parseQueryText(text string) *GetVoiceQuery {
	q := &GetVoiceQuery{
		Text: text,
	}

	cur := 0
	args := make([]string, 0)
	for {
		groups := voiceQueryArgPatt.FindStringSubmatch(text[cur:])
		if len(groups) == 0 {
			break
		}
		args = append(args, groups[voiceQueryArgPatt.SubexpIndex("arg")])
		cur += len(groups[0])
	}

	q.Text = text[cur:]

	for _, arg := range args {
		ss := strings.SplitN(arg, "=", 2)
		if len(ss) == 0 {
			continue
		}

		key := ss[0]
		value := ""
		if len(ss) >= 2 {
			value = strings.Trim(ss[1], `"'`)
		}

		switch key {
		case "i", "index", "p", "索引", "游戏":
			q.Index = value
		case "ch", "角色":
			q.Character = value
		}
	}

	return q
}
