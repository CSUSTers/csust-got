# Media ASR Runtime Helper

Shared runtime-global base skill for `/skills/media-asr/asr_client.pl`.
Bot-local `media-asr/SKILL.md` in each bot (`bot-prod` / `bot-rq`) takes higher priority (priority 2 > priority 1) and defines the exact bot-specific workflow and tool boundaries.

## Commands

```bash
perl /skills/media-asr/asr_client.pl probe
```
