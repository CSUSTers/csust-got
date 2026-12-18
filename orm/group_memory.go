package orm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// GroupMemoryDirectory contains the recall index without any item content.
type GroupMemoryDirectory struct {
	Category    string   `json:"category"`
	Directory   string   `json:"directory"`
	Description string   `json:"description"`
	IDs         []string `json:"ids"`
}

const (
	groupDirectoriesField = "directories"
	groupItemFieldPrefix  = "item:"
)

func groupMemoryKey(scope AgentV3Scope) string {
	return agentV3BaseKey(scope) + ":group_catalog"
}

// GroupMemoryCatalog returns the directory index without loading entry bodies.
func GroupMemoryCatalog(ctx context.Context, scope AgentV3Scope) ([]GroupMemoryDirectory, error) {
	data, err := rc.HGet(ctx, groupMemoryKey(scope), groupDirectoriesField).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var catalog []GroupMemoryDirectory
	err = json.Unmarshal(data, &catalog)
	return catalog, err
}

// ReadGroupMemory reads one entry by ID; when category or directory is non-empty it must match.
func ReadGroupMemory(ctx context.Context, scope AgentV3Scope, category, directory, id string) (*AgentV3MemoryItem, error) {
	if id == "" {
		return nil, nil
	}
	data, err := rc.HGet(ctx, groupMemoryKey(scope), groupItemFieldPrefix+id).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var item AgentV3MemoryItem
	if err := json.Unmarshal(data, &item); err != nil {
		return nil, err
	}
	if item.ID != id || (category != "" && item.Category != category) || (directory != "" && item.Directory != directory) {
		return nil, nil
	}
	return &item, nil
}

// ListGroupMemoryItems returns stored items in scope, optionally filtered by category and/or directory.
func ListGroupMemoryItems(ctx context.Context, scope AgentV3Scope, category, directory string) ([]AgentV3MemoryItem, error) {
	if category != "" || directory != "" {
		catalog, err := GroupMemoryCatalog(ctx, scope)
		if err != nil {
			return nil, err
		}
		fields := make([]string, 0)
		for _, dir := range catalog {
			if category != "" && dir.Category != category {
				continue
			}
			if directory != "" && dir.Directory != directory {
				continue
			}
			for _, id := range dir.IDs {
				fields = append(fields, groupItemFieldPrefix+id)
			}
		}
		if len(fields) == 0 {
			return nil, nil
		}
		values, err := rc.HMGet(ctx, groupMemoryKey(scope), fields...).Result()
		if err != nil {
			return nil, err
		}
		items := make([]AgentV3MemoryItem, 0, len(values))
		for _, val := range values {
			raw, ok := val.(string)
			if !ok {
				continue
			}
			var item AgentV3MemoryItem
			if err := json.Unmarshal([]byte(raw), &item); err != nil {
				return nil, err
			}
			if category != "" && item.Category != category {
				continue
			}
			if directory != "" && item.Directory != directory {
				continue
			}
			items = append(items, item)
		}
		sortGroupMemoryItems(items)
		return items, nil
	}

	fields, err := rc.HGetAll(ctx, groupMemoryKey(scope)).Result()
	if err != nil {
		return nil, err
	}
	items := make([]AgentV3MemoryItem, 0, len(fields))
	for field, data := range fields {
		if !strings.HasPrefix(field, groupItemFieldPrefix) {
			continue
		}
		var item AgentV3MemoryItem
		if err := json.Unmarshal([]byte(data), &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	sortGroupMemoryItems(items)
	return items, nil
}

// SearchGroupMemory matches items (optionally scoped by category/directory) containing all whitespace-separated query terms (case-insensitive).
func SearchGroupMemory(ctx context.Context, scope AgentV3Scope, category, directory, query string) ([]AgentV3MemoryItem, error) {
	items, err := ListGroupMemoryItems(ctx, scope, category, directory)
	if err != nil {
		return nil, err
	}
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return items, nil
	}
	matched := make([]AgentV3MemoryItem, 0, len(items))
	for _, item := range items {
		haystack := strings.ToLower(item.Category + "\n" + item.Directory + "\n" + item.Description + "\n" + item.Content)
		if containsAllTerms(haystack, terms) {
			matched = append(matched, item)
		}
	}
	return matched, nil
}

func containsAllTerms(haystack string, terms []string) bool {
	for _, term := range terms {
		if !strings.Contains(haystack, term) {
			return false
		}
	}
	return true
}

func sortGroupMemoryItems(items []AgentV3MemoryItem) {
	slices.SortFunc(items, func(a, b AgentV3MemoryItem) int {
		return cmp.Or(
			cmp.Compare(a.Category, b.Category),
			cmp.Compare(a.Directory, b.Directory),
			a.CreatedAt.Compare(b.CreatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

// AddGroupMemory applies check to the current chat entries in the insertion transaction.
func AddGroupMemory(ctx context.Context, scope AgentV3Scope, item AgentV3MemoryItem, check func([]AgentV3MemoryItem) string) (string, error) {
	if item.ID == "" || item.Category == "" || item.Directory == "" {
		return "请指定记忆 ID、分类和目录", nil
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now()
	}
	return writeGroupMemory(ctx, scope, item, true, nil, check)
}

// ChangeGroupMemory replaces the entry body, or deletes the entry if replacement is nil.
// When category or directory is empty, the entry is located by ID alone.
func ChangeGroupMemory(ctx context.Context, scope AgentV3Scope, category, directory, id string, replacement *string, check func([]AgentV3MemoryItem) string) (string, error) {
	target := AgentV3MemoryItem{ID: id, Category: category, Directory: directory}
	return writeGroupMemory(ctx, scope, target, false, replacement, check)
}

func resolveGroupMemoryMutation(fields map[string]string, dirs []GroupMemoryDirectory, target AgentV3MemoryItem, add bool, replacement *string) (AgentV3MemoryItem, int, int, string, error) {
	data, exists := fields[groupItemFieldPrefix+target.ID]
	if add {
		if exists {
			return AgentV3MemoryItem{}, -1, -1, "记忆 ID 已存在", nil
		}
		dir := slices.IndexFunc(dirs, func(d GroupMemoryDirectory) bool {
			return d.Category == target.Category && d.Directory == target.Directory
		})
		if dir >= 0 {
			target.Description = dirs[dir].Description
		} else if strings.TrimSpace(target.Description) == "" {
			return AgentV3MemoryItem{}, -1, -1, "新建目录时请提供简短的目录说明", nil
		}
		return target, dir, -1, "", nil
	}
	if !exists {
		return AgentV3MemoryItem{}, -1, -1, "未找到此记忆 ID", nil
	}
	var item AgentV3MemoryItem
	if err := json.Unmarshal([]byte(data), &item); err != nil {
		return AgentV3MemoryItem{}, -1, -1, "", err
	}
	if (target.Category != "" && item.Category != target.Category) || (target.Directory != "" && item.Directory != target.Directory) {
		return AgentV3MemoryItem{}, -1, -1, "该目录下未找到此记忆 ID", nil
	}
	dir := slices.IndexFunc(dirs, func(d GroupMemoryDirectory) bool {
		return d.Category == item.Category && d.Directory == item.Directory
	})
	entry := -1
	if dir >= 0 {
		entry = slices.Index(dirs[dir].IDs, item.ID)
	}
	if entry < 0 {
		return AgentV3MemoryItem{}, -1, -1, "该目录下未找到此记忆 ID", nil
	}
	if replacement != nil {
		item.Content = *replacement
	}
	return item, dir, entry, "", nil
}

func decodeGroupMemoryItems(fields map[string]string) ([]AgentV3MemoryItem, error) {
	items := make([]AgentV3MemoryItem, 0, len(fields))
	for field, data := range fields {
		if !strings.HasPrefix(field, groupItemFieldPrefix) {
			continue
		}
		var existing AgentV3MemoryItem
		if err := json.Unmarshal([]byte(data), &existing); err != nil {
			return nil, err
		}
		items = append(items, existing)
	}
	return items, nil
}

func writeGroupMemory(ctx context.Context, scope AgentV3Scope, target AgentV3MemoryItem, add bool, replacement *string, check func([]AgentV3MemoryItem) string) (string, error) {
	key := groupMemoryKey(scope)
	field := groupItemFieldPrefix + target.ID
	var denial string
	err := agentV3WatchRetry(ctx, []string{key}, func(tx *redis.Tx) error {
		fields, err := tx.HGetAll(ctx, key).Result()
		if err != nil {
			return err
		}
		var dirs []GroupMemoryDirectory
		if data, ok := fields[groupDirectoriesField]; ok {
			if err := json.Unmarshal([]byte(data), &dirs); err != nil {
				return err
			}
		}
		item, dir, entry, reason, err := resolveGroupMemoryMutation(fields, dirs, target, add, replacement)
		if err != nil || reason != "" {
			denial = reason
			return err
		}
		if check != nil {
			items, err := decodeGroupMemoryItems(fields)
			if err != nil {
				return err
			}
			if denial = check(items); denial != "" {
				return nil
			}
		}
		_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			if add || replacement != nil {
				encoded, err := json.Marshal(item)
				if err != nil {
					return err
				}
				pipe.HSet(ctx, key, field, encoded)
				if !add {
					return nil
				}
				if dir >= 0 {
					dirs[dir].IDs = append(dirs[dir].IDs, item.ID)
					slices.Sort(dirs[dir].IDs)
				} else {
					dirs = append(dirs, GroupMemoryDirectory{Category: item.Category, Directory: item.Directory, Description: item.Description, IDs: []string{item.ID}})
					slices.SortFunc(dirs, func(a, b GroupMemoryDirectory) int {
						return cmp.Or(cmp.Compare(a.Category, b.Category), cmp.Compare(a.Directory, b.Directory))
					})
				}
			} else {
				pipe.HDel(ctx, key, field)
				dirs[dir].IDs = slices.Delete(dirs[dir].IDs, entry, entry+1)
				if len(dirs[dir].IDs) == 0 {
					dirs = slices.Delete(dirs, dir, dir+1)
				}
			}
			if len(dirs) == 0 {
				pipe.HDel(ctx, key, groupDirectoriesField)
				return nil
			}
			encoded, err := json.Marshal(dirs)
			if err != nil {
				return err
			}
			pipe.HSet(ctx, key, groupDirectoriesField, encoded)
			return nil
		})
		return err
	})
	return denial, err
}
