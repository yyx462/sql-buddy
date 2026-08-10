# AFK harness moved

Production AFK for this repo is the **shared** harness:

| | |
|--|--|
| Harness repo | `ying.yuxiang/afk-home` |
| Jenkins job | `REDACTED-JOB` |
| Webhook | `https://cicd.example.com/generic-webhook-trigger/invoke?token=REDACTED-JOB` |
| Setup | afk-home `docs/SETUP-GUIDE.md` |
| Product ADR | [`docs/adr/0005-afk-consumer-park-review.md`](../docs/adr/0005-afk-consumer-park-review.md) |

This `afk/` directory is **legacy** (pre multi-repo split). Do not add a
product `Jenkinsfile.afk`. Labels on this repo: `ready-for-agent`,
`afk:in-progress`.
