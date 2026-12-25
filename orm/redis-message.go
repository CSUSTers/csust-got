package orm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"csust-got/log"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	. "gopkg.in/telebot.v3"
)

// ErrInvalidCachedMessage distinguishes recoverable cache corruption from Redis failures.
var ErrInvalidCachedMessage = errors.New("invalid cached message")

// SetMessage stores the full snapshot unless the cache already holds a newer edit of the same message.
func SetMessage(msg *Message) error {
	return SetMessageWithSeq(msg, 0)
}

// SetMessageWithSeq breaks same-second edit ties with seq, a process-monotonic receive order; legacy snapshots count as seq 0.
func SetMessageWithSeq(msg *Message, seq uint64) error {
	if msg == nil {
		return ErrMessageIsNil
	}

	key := wrapKeyWithChatMsg("message_full", msg.Chat.ID, msg.ID)

	jsonData, err := json.Marshal(cachedMessageSnapshot{Message: msg, CacheSeq: seq})
	if err != nil {
		log.Error("marshal message to json failed", zap.Int64("chat", msg.Chat.ID), zap.Int("message", msg.ID), zap.Error(err))
		return err
	}

	if err = setMessageIfNewer(context.TODO(), key, msg, seq, jsonData); err != nil {
		log.Error("set message to redis failed", zap.Int64("chat", msg.Chat.ID), zap.Int("message", msg.ID), zap.Error(err))
		return err
	}
	return nil
}

type cachedMessageSnapshot struct {
	*Message
	CacheSeq uint64 `json:"csust_cache_seq,omitempty"`
}

// setMessageScript replaces the snapshot only when the incoming (edit_date, date, seq) is at least as new as the stored one.
var setMessageScript = redis.NewScript(botMessageReferencesLua + `
local stored = redis.call('GET', KEYS[1])
if stored then
  local ok, current = pcall(cjson.decode, stored)
  if ok and type(current) == 'table' then
    local edit = tonumber(current['edit_date']) or 0
    local date = tonumber(current['date']) or 0
    local seq = tonumber(current['csust_cache_seq']) or 0
    local newEdit = tonumber(ARGV[2])
    local newDate = tonumber(ARGV[3])
    local newSeq = tonumber(ARGV[5])
    if newEdit < edit or (newEdit == edit and (newDate < date or (newDate == date and newSeq < seq))) then
      return 0
    end
  end
end
lifecyclePrefix = ARGV[6]
renewStandalone(cjson.decode(ARGV[7]), ARGV[4])
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[4])
return 1
`)

func setMessageIfNewer(ctx context.Context, key string, msg *Message, seq uint64, jsonData []byte) error {
	ttl := int64(messageCacheTTL.Seconds())
	candidates, err := json.Marshal(lifecycleCandidateIDs(msg))
	if err != nil {
		return err
	}
	return setMessageScript.Run(ctx, rc, botMessageLifecycleKeys(key, msg.Chat.ID), jsonData, msg.LastEdit, msg.Unixtime, ttl, strconv.FormatUint(seq, 10), botMessageLifecyclePrefix(msg.Chat.ID), candidates).Err()
}

type messageSnapshot struct {
	message *Message
	seq     uint64
}

// compareMessageSnapshots orders snapshots of one message by edit time, send time, then receive sequence.
func compareMessageSnapshots(a, b messageSnapshot) int {
	if c := cmp.Compare(a.message.LastEdit, b.message.LastEdit); c != 0 {
		return c
	}
	if c := cmp.Compare(a.message.Unixtime, b.message.Unixtime); c != 0 {
		return c
	}
	return cmp.Compare(a.seq, b.seq)
}

const (
	messageStreamMaxLen       int64 = 1000
	messageStreamFieldMessage       = "message"
	messageStreamFieldID            = "id"
	messageStreamFieldEdited        = "edited"
	messageStreamFieldSeq           = "seq"
)

// MessageStreamQuery selects cached messages by Telegram message ID; zero bounds are open.
type MessageStreamQuery struct {
	MinID   int
	MaxID   int
	Count   int64
	Reverse bool
}

// PushMessageToStream appends a message snapshot; entry IDs are server-generated so late or edited pushes never fail.
func PushMessageToStream(msg *Message) error {
	return PushMessageToStreamWithSeq(msg, 0)
}

// PushMessageToStreamWithSeq records seq so readers can order same-second edits by receive order.
func PushMessageToStreamWithSeq(msg *Message, seq uint64) error {
	if msg == nil {
		return ErrMessageIsNil
	}

	key := wrapKeyWithChat("message_stream", msg.Chat.ID)

	jsonData, err := json.Marshal(msg)
	if err != nil {
		log.Error("marshal message to json failed", zap.Int64("chat", msg.Chat.ID), zap.Int("message", msg.ID), zap.Error(err))
		return err
	}

	values := []any{messageStreamFieldID, strconv.Itoa(msg.ID), messageStreamFieldMessage, jsonData}
	if msg.LastEdit != 0 {
		values = append(values, messageStreamFieldEdited, "1")
	}
	if seq != 0 {
		values = append(values, messageStreamFieldSeq, strconv.FormatUint(seq, 10))
	}
	candidates, err := json.Marshal(lifecycleCandidateIDs(msg))
	if err != nil {
		return err
	}
	args := make([]any, 0, 12)
	args = append(args, messageStreamMaxLen, int64(messageCacheTTL.Seconds()), botMessageLifecyclePrefix(msg.Chat.ID), candidates)
	args = append(args, values...)
	resp := pushMessageStreamScript.Run(context.TODO(), rc, botMessageLifecycleKeys(key, msg.Chat.ID), args...)
	if resp.Err() != nil {
		log.Error("push message to redis stream failed", zap.Int64("chat", msg.Chat.ID), zap.Int("message", msg.ID), zap.Error(resp.Err()))
		return resp.Err()
	}
	return nil
}

var pushMessageStreamScript = redis.NewScript(botMessageReferencesLua + `
lifecyclePrefix = ARGV[3]
local excess = redis.call('XLEN', KEYS[1]) + 1 - tonumber(ARGV[1])
local removed = {}
if excess > 0 then removed = redis.call('XRANGE', KEYS[1], '-', '+', 'COUNT', excess) end
local refs = {}
for _, id in ipairs(cjson.decode(ARGV[4])) do
  if retain(id) then refs[id] = true end
end
local values = {}
for i = 5, #ARGV do table.insert(values, ARGV[i]) end
table.insert(values, 'lifecycle_refs')
table.insert(values, cjson.encode(refs))
redis.call('EXPIRE', KEYS[2], ARGV[2])
redis.call('EXPIRE', KEYS[3], ARGV[2])
redis.call('XADD', KEYS[1], '*', unpack(values))
redis.call('EXPIRE', KEYS[1], ARGV[2])
redis.call('XTRIM', KEYS[1], 'MAXLEN', ARGV[1])
for _, record in ipairs(removed) do
  local fields = record[2]
  for i = 1, #fields, 2 do
    if fields[i] == 'lifecycle_refs' then
      local refs = cjson.decode(fields[i + 1])
      for id, _ in pairs(refs) do release(id) end
    end
  end
end
return 1
`)

// GetMessage 从 Redis 获取完整的消息结构体
func GetMessage(chatID int64, messageID int) (*Message, error) {
	return getMessageContext(context.Background(), rc, chatID, messageID)
}

// GetMessageContext isolates the connection so cancellation can interrupt socket reads.
func GetMessageContext(ctx context.Context, chatID int64, messageID int) (*Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ctx.Done() == nil {
		return getMessageContext(ctx, rc, chatID, messageID)
	}
	reader := NewMessageReader(ctx)
	defer reader.Close()
	client, err := reader.beginOp()
	if err != nil {
		return nil, err
	}
	msg, err := getMessageContext(ctx, client, chatID, messageID)
	reader.endOp(err)
	return msg, err
}

type messageReaderPool struct {
	base    *redis.Client
	options redis.Options
	idle    chan *redis.Client
	mu      sync.Mutex
	closed  bool
}

var (
	readerPoolMu sync.Mutex
	readerPool   *messageReaderPool
)

func getMessageReaderPool() *messageReaderPool {
	base := rc
	readerPoolMu.Lock()
	defer readerPoolMu.Unlock()
	if readerPool != nil && readerPool.base == base && !readerPool.closed {
		return readerPool
	}
	if readerPool != nil {
		old := readerPool
		readerPool = nil
		_ = old.closeAll()
	}
	if base == nil {
		return nil
	}
	opts := *base.Options()
	opts.ContextTimeoutEnabled = true
	opts.PushNotificationProcessor = nil
	opts.MaintNotificationsConfig = nil
	opts.ClientSideCacheConfig = nil
	opts.PoolSize = 1
	opts.MinIdleConns = 0
	capSize := max(base.Options().PoolSize, 8)
	readerPool = &messageReaderPool{
		base:    base,
		options: opts,
		idle:    make(chan *redis.Client, capSize),
	}
	return readerPool
}

func (p *messageReaderPool) get() *redis.Client {
	select {
	case client := <-p.idle:
		return client
	default:
		opts := p.options
		return redis.NewClient(&opts)
	}
}

func (p *messageReaderPool) put(client *redis.Client) {
	if client == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = client.Close()
		return
	}
	select {
	case p.idle <- client:
		p.mu.Unlock()
	default:
		p.mu.Unlock()
		_ = client.Close()
	}
}

func (p *messageReaderPool) closeAll() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	var errs []error
	for {
		select {
		case client := <-p.idle:
			if err := client.Close(); err != nil {
				errs = append(errs, err)
			}
		default:
			return errors.Join(errs...)
		}
	}
}

func closeSharedMessageReaderClient() error {
	readerPoolMu.Lock()
	pool := readerPool
	readerPool = nil
	readerPoolMu.Unlock()
	if pool == nil {
		return nil
	}
	return pool.closeAll()
}

// MessageReader is an operation-scoped, cancellable batch reader backed by a pooled Redis client.
type MessageReader struct {
	ctx       context.Context
	pool      *messageReaderPool
	client    *redis.Client
	stop      func() bool
	closed    chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	inFlight int
	isClosed bool
	dirty    bool
}

// NewMessageReader checks out a pooled cancellable client for a message query operation.
func NewMessageReader(ctx context.Context) *MessageReader {
	if ctx == nil {
		ctx = context.Background()
	}
	pool := getMessageReaderPool()
	var client *redis.Client
	if pool != nil && ctx.Err() == nil {
		client = pool.get()
	}
	reader := &MessageReader{
		ctx:    ctx,
		pool:   pool,
		client: client,
		closed: make(chan struct{}),
	}
	if client != nil && ctx.Done() != nil {
		reader.stop = context.AfterFunc(ctx, func() {
			_ = client.Close()
			close(reader.closed)
		})
	}
	return reader
}

func (r *MessageReader) beginOp() (*redis.Client, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isClosed || r.client == nil {
		return nil, net.ErrClosed
	}
	r.inFlight++
	return r.client, nil
}

func (r *MessageReader) endOp(err error) {
	r.mu.Lock()
	r.inFlight--
	if err != nil && !errors.Is(err, redis.Nil) {
		r.dirty = true
	}
	r.mu.Unlock()
}

// Close returns a healthy client to the pool or closes an active/canceled client and joins cleanup.
func (r *MessageReader) Close() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.isClosed = true
		busy := r.inFlight > 0
		dirty := r.dirty
		r.mu.Unlock()

		if r.client == nil {
			close(r.closed)
			return
		}
		if r.stop != nil && !r.stop() {
			<-r.closed
			return
		}
		if busy || dirty || r.ctx.Err() != nil || r.pool == nil {
			_ = r.client.Close()
		} else {
			r.pool.put(r.client)
		}
		close(r.closed)
	})
}

// GetMessages skips missing or malformed records; Redis failures remain operation errors.
func (r *MessageReader) GetMessages(chatID int64, messageIDs []int) (map[int]*Message, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	messages := make(map[int]*Message, len(messageIDs))
	if len(messageIDs) == 0 {
		return messages, nil
	}
	client, err := r.beginOp()
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(messageIDs))
	for i, id := range messageIDs {
		keys[i] = wrapKeyWithChatMsg("message_full", chatID, id)
	}
	values, err := client.MGet(r.ctx, keys...).Result()
	r.endOp(err)
	if r.ctx.Err() != nil {
		return nil, r.ctx.Err()
	}
	if err != nil {
		log.Error("get messages from redis failed", zap.Int64("chat", chatID), zap.Error(err))
		return nil, err
	}
	for i, value := range values {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		if value == nil {
			continue
		}
		data, ok := value.(string)
		if !ok {
			continue
		}
		message, err := decodeCachedMessage([]byte(data))
		if err != nil {
			log.Error("decode cached message failed", zap.Int64("chat", chatID), zap.Int("message", messageIDs[i]), zap.Error(err))
			continue
		}
		messages[messageIDs[i]] = message
	}
	return messages, nil
}

func getMessageContext(ctx context.Context, client *redis.Client, chatID int64, messageID int) (*Message, error) {
	key := wrapKeyWithChatMsg("message_full", chatID, messageID)

	jsonData, err := client.Get(ctx, key).Bytes()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.Error("get message from redis failed", zap.Int64("chat", chatID), zap.Int("message", messageID), zap.Error(err))
		}
		return nil, err
	}

	msg, err := decodeCachedMessage(jsonData)
	if err != nil {
		log.Error("decode cached message failed", zap.Int64("chat", chatID), zap.Int("message", messageID), zap.Error(err))
		return nil, err
	}

	return msg, nil
}

// GetMessagesFromStream returns distinct messages in the query range sorted by message ID, keeping the newest snapshot per ID by edit time, send time, receive sequence, then stream order.
func GetMessagesFromStream(chatID int64, query MessageStreamQuery) ([]*Message, error) {
	messages, _, err := getMessagesFromStream(context.Background(), rc, chatID, query, false)
	return messages, err
}

// GetMessagesFromStreamBestEffort skips malformed stream records and returns the number of records scanned.
func GetMessagesFromStreamBestEffort(chatID int64, query MessageStreamQuery) ([]*Message, int, error) {
	return getMessagesFromStream(context.Background(), rc, chatID, query, true)
}

// GetMessagesFromStreamBestEffort skips malformed snapshots and returns the number scanned.
func (r *MessageReader) GetMessagesFromStreamBestEffort(chatID int64, query MessageStreamQuery) ([]*Message, int, error) {
	client, err := r.beginOp()
	if err != nil {
		return nil, 0, err
	}
	msgs, scanned, err := getMessagesFromStream(r.ctx, client, chatID, query, true)
	r.endOp(err)
	return msgs, scanned, err
}

// GetMessagesFromStream reads distinct cached messages using the operation's context.
func (r *MessageReader) GetMessagesFromStream(chatID int64, query MessageStreamQuery) ([]*Message, error) {
	client, err := r.beginOp()
	if err != nil {
		return nil, err
	}
	messages, _, err := getMessagesFromStream(r.ctx, client, chatID, query, false)
	r.endOp(err)
	return messages, err
}

func getMessagesFromStream(ctx context.Context, client *redis.Client, chatID int64, query MessageStreamQuery, bestEffort bool) ([]*Message, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	key := wrapKeyWithChat("message_stream", chatID)

	records, err := client.XRevRangeN(ctx, key, "+", "-", messageStreamMaxLen).Result()
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if err != nil {
		log.Error("get messages from redis stream failed", zap.Int64("chat", chatID),
			zap.Int("min", query.MinID), zap.Int("max", query.MaxID), zap.Error(err))
		return nil, 0, err
	}

	// Snapshots are stored concurrently, so an older snapshot may be appended after a newer edit.
	latest := make(map[int]messageSnapshot, len(records))
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, len(records), err
		}
		seen := false
		if id, ok := streamRecordMessageID(record); ok {
			if !query.contains(id) {
				continue
			}
			_, seen = latest[id]
		}

		message, err := decodeStreamRecord(chatID, record)
		if err != nil {
			if bestEffort || seen {
				continue
			}
			return nil, len(records), err
		}
		if !query.contains(message.ID) {
			continue
		}
		snapshot := messageSnapshot{message: message, seq: streamRecordSeq(record)}
		if current, ok := latest[message.ID]; ok && compareMessageSnapshots(snapshot, current) <= 0 {
			continue
		}
		latest[message.ID] = snapshot
	}

	messages := make([]*Message, 0, len(latest))
	for _, snapshot := range latest {
		messages = append(messages, snapshot.message)
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].ID < messages[j].ID })
	if query.Count > 0 && int64(len(messages)) > query.Count {
		if query.Reverse {
			messages = messages[int64(len(messages))-query.Count:]
		} else {
			messages = messages[:query.Count]
		}
	}
	if query.Reverse {
		slices.Reverse(messages)
	}
	return messages, len(records), nil
}

func (q MessageStreamQuery) contains(id int) bool {
	return (q.MinID <= 0 || id >= q.MinID) && (q.MaxID <= 0 || id <= q.MaxID)
}

func streamRecordMessageID(record redis.XMessage) (int, bool) {
	if raw, ok := record.Values[messageStreamFieldID].(string); ok {
		if id, err := strconv.Atoi(raw); err == nil && id > 0 {
			return id, true
		}
		return 0, false
	}
	seq, _, found := strings.Cut(record.ID, "-")
	if !found {
		return 0, false
	}
	id, err := strconv.Atoi(seq)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func streamRecordSeq(record redis.XMessage) uint64 {
	raw, ok := record.Values[messageStreamFieldSeq].(string)
	if !ok {
		return 0
	}
	seq, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return seq
}

func decodeStreamRecord(chatID int64, record redis.XMessage) (*Message, error) {
	encoded, ok := record.Values[messageStreamFieldMessage].(string)
	if !ok {
		err := fmt.Errorf("%w: invalid_stream_message_field", ErrInvalidCachedMessage)
		log.Error("decode cached stream message failed", zap.Int64("chat", chatID), zap.String("stream", record.ID),
			zap.String("field", messageStreamFieldMessage), zap.Error(err))
		return nil, err
	}
	message, err := decodeCachedMessage([]byte(encoded))
	if err != nil {
		log.Error("decode cached stream message failed", zap.Int64("chat", chatID), zap.String("stream", record.ID),
			zap.String("field", messageStreamFieldMessage), zap.Error(err))
		return nil, err
	}
	return message, nil
}

var (
	cachedPollKeyMarker  = []byte(`"poll"`)
	cachedPollNullMarker = []byte(`"poll":null`)
)

func decodeCachedMessage(data []byte) (*Message, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: invalid_message_shape", ErrInvalidCachedMessage)
	}
	if bytes.Count(trimmed, cachedPollKeyMarker) == bytes.Count(trimmed, cachedPollNullMarker) {
		var message Message
		if err := json.Unmarshal(trimmed, &message); err != nil {
			return nil, fmt.Errorf("%w: invalid_json", ErrInvalidCachedMessage)
		}
		return &message, nil
	}

	// Telebot marshals PollType as an object but only decodes its string form.
	// Keep integer precision while normalizing nested cached polls.
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("%w: invalid_json", ErrInvalidCachedMessage)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: invalid_json", ErrInvalidCachedMessage)
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("%w: invalid_message_shape", ErrInvalidCachedMessage)
	}
	if err := normalizeCachedPollTypes(value); err != nil {
		return nil, err
	}

	normalized, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid_message_shape", ErrInvalidCachedMessage)
	}
	var message Message
	if err := json.Unmarshal(normalized, &message); err != nil {
		return nil, fmt.Errorf("%w: invalid_message_schema", ErrInvalidCachedMessage)
	}
	return &message, nil
}

func normalizeCachedPollTypes(value any) error {
	switch typed := value.(type) {
	case map[string]any:
		if rawPoll, exists := typed["poll"]; exists && rawPoll != nil {
			poll, ok := rawPoll.(map[string]any)
			if !ok {
				return fmt.Errorf("%w: invalid_poll", ErrInvalidCachedMessage)
			}
			if err := normalizeCachedPollType(poll); err != nil {
				return err
			}
		}
		for _, nested := range typed {
			if err := normalizeCachedPollTypes(nested); err != nil {
				return err
			}
		}
	case []any:
		for _, nested := range typed {
			if err := normalizeCachedPollTypes(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeCachedPollType(poll map[string]any) error {
	rawType, exists := poll["type"]
	if !exists {
		return fmt.Errorf("%w: invalid_poll_type", ErrInvalidCachedMessage)
	}

	var pollType string
	switch typed := rawType.(type) {
	case string:
		pollType = typed
	case map[string]any:
		if len(typed) != 1 {
			return fmt.Errorf("%w: invalid_poll_type", ErrInvalidCachedMessage)
		}
		var ok bool
		pollType, ok = typed["type"].(string)
		if !ok {
			return fmt.Errorf("%w: invalid_poll_type", ErrInvalidCachedMessage)
		}
	default:
		return fmt.Errorf("%w: invalid_poll_type", ErrInvalidCachedMessage)
	}

	if pollType != string(PollRegular) && pollType != string(PollQuiz) {
		return fmt.Errorf("%w: invalid_poll_type", ErrInvalidCachedMessage)
	}
	poll["type"] = pollType
	return nil
}
