package agentv3

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"csust-got/config"

	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const agentV3SubmitSkillName = "submit"

const (
	errSubmitEmpty       safeDomainError = "the answer is empty; its text belongs into the heredoc"
	errSubmitNoFile      safeDomainError = "--caption, --name and --as belong after a --file"
	errSubmitNoValue     safeDomainError = "a value is missing after "
	errSubmitArgument    safeDomainError = "the text belongs into the heredoc, not on the command line; quote a value that has spaces"
	errSubmitTextOptions safeDomainError = "options such as --rich and --file belong on the command line, not into the text"
	errSubmitNoRich      safeDomainError = "--rich is not enabled for this agent"
	errSubmitBackslash   safeDomainError = `a backslash got lost: in the JSON of the call \frac is written \\frac`
	errSubmitReportImage safeDomainError = "a scheduled task cannot show images of /workspace in the text, send them with --file"
)

var submitTextOptionPattern = regexp.MustCompile(`^--(?:rich|file|caption|name|as)\b|\n--file ` + workspaceImagePrefix)

func agentV3SubmitSkill(chatCfg *config.AgentConfig, cfg *config.AgentV3Config) agentV3SkillDescriptor {
	description := "Hand in the answer. Every answer goes to the chat this way, small talk too; other text is not sent. Run the command bot submit in bash, as the description of bash shows, with the whole answer in the heredoc: it goes out exactly as written, Markdown is not rendered, and the turn ends. " +
		"To send files of /workspace along, add --file /workspace/report.md --caption 'caption' for each of them."
	content := fmt.Sprintf(agentV3SubmitUsage, cfg.RuntimeMaxSendFilesPerTurn(), cfg.RuntimeMaxSendFileBytes()>>20)
	if chatCfg != nil && chatCfg.Agent != nil && chatCfg.Agent.Rich {
		description += " For headings, tables, code blocks, formulas or images in the text, add --rich, then its Markdown is rendered; only for that, call load_skill first if the full text of this skill is not visible in this conversation."
		content += agentV3SubmitRichUsage
	}
	return agentV3SkillDescriptor{Name: agentV3SubmitSkillName, Description: description, Content: content, run: submitAnswer}
}

const agentV3SubmitUsage = `# Submit

The command bot submit in bash hands in the answer: the text and the files go to the chat together and the turn ends. It goes out for real, so never submit a test. Do it once, when all work is done. If something is refused, the result says why: correct it and submit again.

bot submit [options] <<'ANSWER'
text
ANSWER

--file <path>                send this file of /workspace
--caption <text>             after --file: its caption
--name <file name>           after --file: the name shown in the chat, in any language
--as document|audio|video    after --file: how it is sent. Default: .mp4 as video, .mp3 and .m4a as audio, all others as document

<example>
bot submit --file /workspace/report.md --caption '报错明细' <<'ANSWER'
一共 12 处报错，都来自连接池。
ANSWER
</example>

- Keep the quotes around the end marker, or the shell changes dollar signs, backticks and backslashes in the text. If the text has a line that is only ANSWER, take another marker.
- For a text of more than 8000 characters, save it with the tool write as /workspace/answer.md and run bot submit < /workspace/answer.md
- For files without a text, leave out the heredoc.
- At most %d files of %d MiB each. Paths have only ASCII letters, digits, . _ - and no hidden parts. Types: srt, vtt, ass, txt, md, csv, tsv, json, jsonl, yaml, yml, xml, log, pdf, zip, gz, tgz, png, jpg, jpeg, webp, mp3, m4a, ogg, opus, wav, flac, aac, mp4, mov, webm, mkv.
- The text appears exactly as you write it. Markdown is not rendered.
`

const agentV3SubmitRichUsage = `
## Rich Markdown

With the option --rich the Markdown of the text is rendered, for headings, lists, tables, formulas, images or foldable parts. It is GitHub Flavored Markdown with these differences:

- A single line break does not start a new line, also not in a quote. Leave an empty line between paragraphs, and a line with only > between the lines of a quote.
- More formatting: ==marked==, <tg-spoiler>hidden</tg-spoiler>, <u>underlined</u>, H<sub>2</sub>O, x<sup>2</sup>, footnotes[^1] with a line of their own: [^1]: text
- Formulas are LaTeX: $x^2$ within a line, $$x^2$$ as a block. \( \) and \[ \] do not work.
- Outside code, put a backslash before a $ that is not part of a formula.
- Table cells take only formatting within a line: no line breaks, lists, code blocks or images. At most 20 columns.
- Foldable part: <details><summary>Title</summary>, an empty line, the content, an empty line, </details>. With <details open> it starts unfolded. Inside other HTML block tags Markdown is not rendered.
- An image is a block of its own between empty lines: ![](https://example.com/a.png "caption"), or for /workspace/charts/a.png ![](workspace://charts/a.png "caption"). Workspace images: .jpg, .jpeg, .png, .webp, at most 10 of 5 MiB each and 20 MiB together, not in scheduled tasks. Everything else goes with --file.
- Limits: 32768 characters (12000 in scheduled tasks), 500 blocks (each list item and table row counts), 16 levels.

<example>
bot submit --rich <<'ANSWER'
# 报错统计

| 时间 | 次数 |
|:--|--:|
| 10:00 | **7** |

平均 $\frac{7}{2}$ 次。
ANSWER
</example>
`

// richSyntaxNotice must not sound as if the chat could not show rich text.
const richSyntaxNotice = "Not sent yet: --rich works here, but you have not read its syntax in this conversation. It follows. Check your text against it and submit again, unchanged if it is right."

type submittedAnswer struct {
	text  string
	rich  bool
	files []submittedFile
}

func parseSubmittedAnswer(command botCommand) (submittedAnswer, error) {
	answer := submittedAnswer{text: strings.TrimSpace(command.input)}
	for args := command.args; len(args) > 0; {
		option, value, hasValue := strings.Cut(args[0], "=")
		args = args[1:]
		switch option {
		case "--rich":
			answer.rich = true
			continue
		case "--file", "--caption", "--name", "--as":
		default:
			if strings.HasPrefix(option, "--") {
				return answer, safeDomainError("unknown option " + option)
			}
			return answer, errSubmitArgument
		}
		if !hasValue {
			if len(args) == 0 {
				return answer, errSubmitNoValue + safeDomainError(option)
			}
			value, args = args[0], args[1:]
		}
		value = strings.TrimSpace(value)
		if option == "--file" {
			answer.files = append(answer.files, submittedFile{path: value})
			continue
		}
		if len(answer.files) == 0 {
			return answer, errSubmitNoFile
		}
		file := &answer.files[len(answer.files)-1]
		switch option {
		case "--caption":
			file.caption = value
		case "--name":
			file.name = value
		case "--as":
			file.sendAs = value
		}
	}
	switch {
	case answer.text == "" && len(answer.files) == 0:
		return answer, errSubmitEmpty
	case submitTextOptionPattern.MatchString(answer.text):
		return answer, errSubmitTextOptions
	case strings.ContainsAny(answer.text, "\b\f"):
		// \beta or \frac, whose backslash the JSON has taken as an escape.
		return answer, errSubmitBackslash
	}
	return answer, nil
}

// submitAnswer runs the submit skill. A complete answer ends the turn, see runLoop.
func submitAnswer(ctx context.Context, usage string, command botCommand) string {
	tc := GetTurnContext(ctx)
	var sent []string
	notSent := func(err error) string {
		reason := safeTelegramMediaError(err, tc.Bot).Error()
		if known, ok := errors.AsType[safeToolError](err); ok {
			reason = known.safeToolMessage()
		}
		zap.L().Warn("agentv3: answer not submitted", zap.String("agent", tc.Config.Name), zap.String("run_id", tc.RunID), zap.String("reason", reason))
		if len(sent) > 0 {
			reason += ". Already in the chat: " + strings.Join(sent, ", ") + ". Submit only the rest"
		}
		return "Not sent: " + reason + "."
	}

	answer, err := parseSubmittedAnswer(command)
	if err != nil {
		return notSent(err)
	}
	if answer.rich && !tc.Config.IsAgentV3RichEnabled() {
		return notSent(errSubmitNoRich)
	}
	if visible, _ := ctx.Value(agentV3VisibleSkillsKey{}).(agentV3VisibleSkills); answer.rich && visible.responses[agentV3SubmitSkillName] != usage {
		return richSyntaxNotice + "\n\n" + usage
	}
	if limit := config.BotConfig.AgentV3.RuntimeMaxSendFilesPerTurn(); len(answer.files) > limit {
		return notSent(safeDomainError("more than " + strconv.Itoa(limit) + " files"))
	}
	for i := range answer.files {
		file := &answer.files[i]
		if err := file.check(ctx, tc); err != nil {
			return notSent(workspaceFileError(file.path, err))
		}
	}

	if answer.text != "" {
		text, err := answer.sendText(ctx, tc)
		if err != nil {
			return notSent(err)
		}
		tc.answer.add(text)
		sent = append(sent, "the text")
	}
	for i := range answer.files {
		file := &answer.files[i]
		message, err := file.send(ctx, tc)
		if err != nil {
			return notSent(workspaceFileError(file.path, err))
		}
		if tc.answer.sent == nil {
			tc.answer.sent = message
		}
		tc.answer.deliveredAll = append(tc.answer.deliveredAll, message)
		sent = append(sent, file.path)
	}
	tc.submitted = true
	return "Submitted."
}

type modelResponseKey struct{}

func (a *submittedAnswer) sendText(ctx context.Context, tc *TurnContext) (telegramResponseResult, error) {
	switch {
	case tc.Background:
		// The text goes out with the report of the scheduled task, which cannot upload images.
		if a.rich && richWorkspaceImagePattern.MatchString(a.text) {
			return telegramResponseResult{}, errSubmitReportImage
		}
		return telegramResponseResult{response: a.text, rich: a.rich}, nil
	case a.rich:
		message, err := telegramDeliverer{ctx: ctx}.withFloodRetry(true, func() (*tb.Message, error) {
			return sendTelegramRichAnswer(ctx, tc, tc.Bot, a.text)
		})
		if err != nil {
			return telegramResponseResult{}, err
		}
		message.Text = a.text
		return telegramResponseResult{response: a.text, sent: message, deliveredAll: []*tb.Message{message}}, nil
	default:
		parts := outputParts{payload: a.text}
		if response, ok := ctx.Value(modelResponseKey{}).(*schema.Message); ok {
			parts.reason = splitOutputWithReason(response.Content, response.ReasoningContent, &tc.Config.Format).reason
		}
		return sendTelegramAnswer(ctx, tc.Bot, tc.Message, parts, &tc.Config.Format)
	}
}
