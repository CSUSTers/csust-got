package agentv3

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/samber/lo"
)

const (
	botCommandsPerCall    = 8
	botCommandMaxBytes    = 256 << 10
	botShellMaxBytes      = 28 << 10 // The Runtime refuses commands of 32 KiB, which includes the environment.
	botCommandsDirPattern = "/workspace/.bot/%s"
)

var errBotCommandInvalid = errors.New("invalid bot command")

// botCommand is one call of `bot <name> <args>` in the shell with its standard input.
type botCommand struct {
	args  []string
	input string
}

// botShellFunction defines the shell command bot. The Runtime cannot reach the bot, so a call only leaves its
// arguments and its standard input in the workspace; the bot reads them when the shell command has ended.
const botShellFunction = `bot() { ` +
	`local d=%[1]s n=1; mkdir -p "$d" || return; ` +
	`find "${d%%/*}" -mindepth 1 -maxdepth 1 -mmin +60 -exec rm -rf {} + 2>/dev/null; ` +
	`until mkdir "$d/$n" 2>/dev/null; do n=$((n+1)); [ "$n" -le %[2]d ] || { echo "bot: at most %[2]d calls in one command" >&2; return 1; }; done; ` +
	`{ printf '%%s\0' "$#" "$@" && cat; } >"$d/$n/part" && mv "$d/$n/part" "$d/$n/request"; }`

func withBotShellFunction(command string) (shell, dir string) {
	dir = fmt.Sprintf(botCommandsDirPattern, rand.Text())
	return fmt.Sprintf(botShellFunction, dir, botCommandsPerCall) + "\n" + command, dir
}

var (
	botCommandNamePattern = regexp.MustCompile(`(?:^|[\n;&|({]|\b(?:then|do|else)\s)[ \t]*bot[ \t]+([a-z-]+)`)
	unquotedAnswerPattern = regexp.MustCompile(`\bbot[ \t]+submit\b[^\n]*<<-?[ \t]*[A-Za-z_]\w*`)
)

func callsBotCommand(shell, name string) bool {
	return lo.ContainsBy(botCommandNamePattern.FindAllStringSubmatch(shell, -1), func(match []string) bool { return match[1] == name })
}

// refuseSubmission says what is wrong with a shell command that would hand in a damaged answer.
func refuseSubmission(shell string) string {
	if at := unquotedAnswerPattern.FindStringIndex(shell); at != nil && strings.ContainsAny(shell[at[1]:], "$`\\") {
		return "Not run, nothing was sent: without quotes around the end marker the shell changes $, ` and \\ in the text. Write bot submit <<'ANSWER'."
	}
	if encoded, err := json.Marshal(shell); err == nil && len(encoded) > botShellMaxBytes {
		return "Not run, nothing was sent: the command is too long. Save the text with the tool write as /workspace/answer.md, then run bot submit with the same options and < /workspace/answer.md instead of the heredoc."
	}
	return ""
}

// runBotCommands runs what a shell command has left in dir and returns the results.
func runBotCommands(ctx context.Context, tc *TurnContext, dir string, submits bool) []string {
	var results []string
	for n := 1; n <= botCommandsPerCall; n++ {
		command, err := readBotCommand(ctx, tc, dir+"/"+strconv.Itoa(n)+"/request")
		if err != nil {
			if n == 1 && submits {
				results = append(results, "Not sent: no answer has arrived from the command ("+safeAgentError(err)+"). If bot submit itself has run, write the whole answer as plain text instead.")
			}
			break
		}
		name := ""
		if len(command.args) > 0 {
			name = command.args[0]
			command.args = command.args[1:]
		}
		skill := tc.V3.SkillCatalog.ByName[name]
		switch {
		case skill.run == nil:
			results = append(results, fmt.Sprintf("bot: there is no command %q. Commands: %s.", name, strings.Join(tc.V3.SkillCatalog.botCommands(), ", ")))
		case tc.submitted:
			results = append(results, "Not run: the answer is already submitted.")
		default:
			results = append(results, skill.run(ctx, agentV3LoadedSkillResponse(skill), command))
		}
	}
	return results
}

func readBotCommand(ctx context.Context, tc *TurnContext, file string) (botCommand, error) {
	stream, err := tc.RuntimeClient.ReadFileStream(ctx, runtimeReadBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, ""), Path: file, MaxBytes: botCommandMaxBytes,
	})
	if err != nil {
		return botCommand{}, err
	}
	defer func() { _ = stream.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(stream.Body, botCommandMaxBytes))
	if err != nil {
		return botCommand{}, err
	}
	return parseBotCommand(string(data))
}

// parseBotCommand reads the number of arguments and the arguments, each with a NUL behind it, and the input.
func parseBotCommand(data string) (botCommand, error) {
	head, rest, found := strings.Cut(data, "\x00")
	count, err := strconv.Atoi(head)
	if !found || err != nil || count < 0 {
		return botCommand{}, errBotCommandInvalid
	}
	command := botCommand{}
	for range count {
		arg, after, found := strings.Cut(rest, "\x00")
		if !found {
			return botCommand{}, errBotCommandInvalid
		}
		command.args, rest = append(command.args, arg), after
	}
	command.input = rest
	return command, nil
}

// botCommands returns the names of the skills that are commands of bot.
func (catalog agentV3SkillCatalog) botCommands() []string {
	names := lo.FilterMap(catalog.Sorted, func(skill agentV3SkillDescriptor, _ int) (string, bool) { return skill.Name, skill.run != nil })
	slices.Sort(names)
	return names
}

// isSubmission reports whether a call hands in an answer.
func isSubmission(call schema.ToolCall) bool {
	var args remoteBashArgs
	return call.Function.Name == agentV3ToolBash && json.Unmarshal([]byte(call.Function.Arguments), &args) == nil &&
		callsBotCommand(args.Command, agentV3SubmitSkillName)
}

// readsSubmitUsage reports whether a call only loads the usage of submit.
func readsSubmitUsage(call schema.ToolCall) bool {
	var args loadSkillArgs
	return call.Function.Name == agentV3ToolLoadSkill && json.Unmarshal([]byte(call.Function.Arguments), &args) == nil &&
		normalizeAgentV3SkillName(args.Name) == agentV3SubmitSkillName
}
