# Launch kit

*30 December 2026. Drafts. Nothing here is posted without a review.*

One message everywhere: **tell one agent, and every agent on every machine knows.**

## Before launch

- [ ] `brew install liliang-cn/tap/cortexdb && cortexdb setup` works on a clean Mac, a clean Linux and Windows
- [ ] 20-second recording: tell Claude Code, ask Codex on another machine
- [ ] The recording is the first thing in both READMEs
- [ ] `compare.html` checked again the day before

## Order

| Day | Where | Time |
| --- | --- | --- |
| Tue | Show HN | 15:00 UTC |
| Tue | X, same hour | 15:30 UTC |
| Wed | r/ClaudeAI | 15:00 UTC |
| Thu | 小红书 | 20:00 Beijing |
| Fri | r/LocalLLaMA | 15:00 UTC |
| Next Tue | r/golang | 15:00 UTC |

Answer every comment for the first 12 hours. Never ask for stars or votes: Hacker News and Reddit remove posts for it.

## Show HN

**Title:** Show HN: CortexDB – one memory for Claude Code, Codex and all your machines

**Body:**

I use Claude Code on one Mac, Codex on another, and agents in a few VMs. Each forgot what I had told the others, so I built one memory they share.

`brew install liliang-cn/tap/cortexdb && cortexdb setup` connects the agents on a machine. On a second machine you pass the address of the first, and both read and write the same brain.

It is one Go binary and one SQLite file. Saving and searching need no language model and no API key. Search by meaning is an embedding model that runs inside the process, in pure Go. If the shared brain is unreachable, saves queue on the machine and go out in order later.

On LongMemEval it finds a right session in the first ten results for 95.3% of 470 questions, with no model at all. That is a retrieval score, not answer accuracy, and the command to reproduce it is in the README.

What it is not good at yet: very short queries can miss a memory that shares no words with them, and Cursor cannot inject recall on every prompt.

MIT. https://github.com/liliang-cn/cortexdb

## X

1. I told Claude Code something once. Codex on my other machine already knew. One Go binary, one SQLite file, no API key. `brew install liliang-cn/tap/cortexdb && cortexdb setup` [recording]
2. It found a right session in the first ten results for 95.3% of 470 LongMemEval questions, with no model. Retrieval, not answers. The command to check it is in the README.
3. Your machines share one brain you host. If it goes offline, saves wait and are sent later. MIT: https://github.com/liliang-cn/cortexdb

## r/ClaudeAI

**Title:** I got tired of telling Claude Code and Codex the same things, so I made them share a memory

**Body:** Preferences, decisions and project facts are captured while you work and recalled before the next prompt. Codex and your other machines see the same ones. When a memory is about a file that has since changed, Claude is told so, with the `git diff` command. Free, MIT, runs on your machine: https://github.com/liliang-cn/cortexdb. I wrote it, and I would like to know where recall gets in your way.

## r/LocalLLaMA

**Title:** Agent memory with no API: SQLite, and an embedding model running in-process in pure Go

**Body:** Two models are built in: granite-embedding-107m-multilingual (219 MB, 12 languages) and bge-small-en-v1.5 (133 MB). No Python and no sidecar. On MIRACL Chinese (200 questions), recall@10 goes from 70.0% by words to 96.5%. Without any model, LongMemEval recall@10 is 90.4%. I wrote it, MIT: https://github.com/liliang-cn/cortexdb

## r/golang

**Title:** CortexDB: embedded agent memory, vector search and a graph on SQLite, in pure Go

**Body:** `go get github.com/liliang-cn/cortexdb/v2`. No CGO. The embedding models run in Go too. SPARQL and openCypher are checked against the W3C and TCK suites. I would like opinions on the `pkg/cortexdb` API: https://github.com/liliang-cn/cortexdb

## 小红书

**标题：** 跟 Claude 说一次，Codex 也记住了

**正文：**

同一句话，以前要跟每个 AI 都说一遍。
现在只说一次。

✅ Claude Code、Codex 共用一份记忆
✅ 换台电脑也在
✅ 一个 SQLite 文件，数据在自己手里
✅ 不用 API key

两行装好：
brew install liliang-cn/tap/cortexdb
cortexdb setup

GitHub 搜 cortexdb，开源免费（我自己写的）

#ClaudeCode #Codex #AI编程 #开源 #程序员
