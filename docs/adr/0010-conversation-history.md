# ADR 0010: a private history of the person's own agent conversations

Status: proposed (2026-12-26). Sources: [planning#490](https://github.com/hepdevorg/planning/issues/490);
owner decisions of 2026-12-25 and 2026-12-26 (build it in Go on SQLite, for omp first, named `hep history`)
and of 2026-12-26 (no setup, a background process, all profiles, each apart: decisions 2, 8, 9 and 10 to 12);
company decision 0020 (hepos Brain owns agent memory).

## Context

Why something was decided is often only in a conversation between a person and their agent. Brain keeps
the decision and asks for evidence; the evidence is in transcripts nobody can search. Those transcripts are
private and hold secrets, other people's details and clients' work.

A trial compared ways to find the right passage. Words and vectors together, 30 lines and up to 3
passages read did nearly as well as a reranker model of 1 GB, and gave no false answer to questions without one.

## Decisions

1. **It is a history, not a memory.** `hep history` holds raw conversation on one computer. It never writes
   to Brain and gives no guidance. An agent takes a quote from it to a Brain proposal, and only the
   person's own words are evidence.

2. **The first search turns it on; only a person turns it on again.** There is no setup. Until the first `search`
   nothing is read, written or downloaded; that search says once what is read, kept and downloaded, and where to change
   it. This replaces the earlier decision that a person says yes at a terminal first: the copy stays on the
   computer, encrypted, holds less than the files it is read from, and shows an agent only what its own profile said.
   `hep history off` lasts. Only `hep history on` undoes it, which asks at a terminal and has no `--yes`, as with
   [ADR 0008](0008-dream-runs-on-your-own-connection.md) (since superseded). As there, an agent that drives the person's own terminal can
   still type `y`: this narrows it and does not rule it out.

   *Who ran `setup`* chose one profile and was told "No other profile". That promise outlives the command: hep takes the
   choice over from the old index as a limit, before it reads anything, and says so once. Only `profiles` in history.yaml
   changes it. The limit is in hep's own file, because history.yaml is not hep's to write. If the choice can't be
   read, or its directory is another one now, hep reads nothing until the person names a profile.

   `~/.config/hep/history.yaml` is the person's: hep reads it and never writes it, because people keep it in dotfile
   repositories or make it read-only. So what `off` and `forget` record is in hep's data directory. A mistake
   in the file stops everything: a line hep doesn't understand may be the one that leaves a client out. So a project that
   doesn't exist and has no conversation is an error, as for `forget`, unless hep found it once. That is
   strict for a file that several computers share; a warning would come after the client's text was read. One function,
   `historyCommands.policy`, decides whether hep may read at all, for every command and the background process.

3. **Little is kept.** What the person sent, pasted and answered, and the text an assistant ended with
   (`stopReason: stop`), from main sessions. omp marks what comes from the person's side with `attribution: user`;
   everything else is injected. A form that timed out was submitted by omp and is not the person's answer. Pasted
   text is kept apart from the person's words.

   *Evidence needs proof that the person typed it.* `attribution: user` is no proof: omp gives it to `omp -p` prompts
   and to the text a command template expands to. Only the composer writes `richText`, so a message without it is
   `unproven`, a pointer. omp also saves pastes as plain text in `richText`, long ones too (seen in 19.8.14), so a
   message of more than 10 lines or 1,000 characters is `unproven` as well; that was 7 of 537 in the owner's profile.
   *Limit:* a shorter paste, and a template used with an image or another attachment, can't be told from typed words
   and count as evidence.

4. **Secrets are masked before the first write**, by `internal/redact`, the list `hep`'s configuration diffs use.
   It prefers masking a harmless word to keeping a secret. A short reply right after an assistant asked for a
   password is masked whole; after a question about a token, a key or a code only a single word is, or the words with
   a digit and at least 6 characters, so that decisions about them stay. It is not complete: a secret that nothing
   names and that does not look random stays, and so does one in a sentence without a pattern. The documentation says
   so. Directories are stored as they are, because exclusions compare them, and masked when shown.

5. **One encrypted SQLite file, without cgo.** `github.com/ncruces/go-sqlite3` (MIT) with FTS5 and its Adiantum file
   layer. A random key per history in `internal/credentials`. The file is in `~/.local/share/hep/history`
   (`$XDG_DATA_HOME`): it is the person's data, which a cache cleaner must not take away, and not configuration, which
   people keep in dotfile repositories. The text is stored once; the word index refers to
   it. Vectors are 384 signed bytes, all compared in Go: a vector index would add a part to delete from.

   *Limit:* this protects a copied file or a backup without the key. It does not protect against programs
   running as the same user: they can ask for the key as hep does, or read omp's own files. Without a credential
   store the key is a file beside the person's other files, so a backup of the home directory has both. Adiantum
   does not authenticate: a changed block is read as noise, which SQLite mostly reports as damage and not always, and
   several copies show which blocks changed.

6. **Deletion is finished or reported as unfinished.** SQLite's `secure_delete` and FTS5's `secure-delete`
   overwrite text, words and vectors; then the write-ahead log is copied and cut to nothing
   (`wal_checkpoint(TRUNCATE)`). Another process reading at that moment blocks it: the command exits `blocked`
   and the next one finishes. FTS5's contentless-delete tables do not support this and are not used. What a
   file system or an SSD keeps of overwritten blocks is out of reach, and encrypted. A session whose transcript is
   gone is forgotten; one that omp archived or moved is not.

   A project is left out by every directory a session works or worked in, as recorded and as it resolves today. One
   function, `Excluded.LeavesOut`, decides this for `history.yaml`, `forget` and reading, from the list `status` shows, so that
   what hep says and does can't differ; a property test compares both on random trees of links. Directories are the
   same by name or by identity (device and inode), for disks that ignore case or how an accent is written. Where a
   link can't be followed, hep claims nothing and does not read the session. A directory that exists can be left out
   before its first conversation, as a client's project should be. One that does not exist and has no conversation is
   an error, so that a misspelled project never looks forgotten. `off` deletes the key first; if the credential store
   refuses, the empty directory stays and the next `off` tries again. If omp's directory can't be read, nothing is.

7. **The model runs in hep.** BAAI/bge-small-en-v1.5 (MIT), 384 dimensions, float32, pinned by revision, size and
   SHA-256. `internal/history/embed` is our own BERT forward pass over the mapped file, with one assembly kernel each
   for amd64 (AVX2, FMA) and arm64 (NEON) and plain Go elsewhere, chosen at run time.

   | Considered (one question, new process) | Time | Memory | Why not |
   |---|---|---|---|
   | rembed (Apache-2.0) | 0.5 s | 376 MB | Copies BERT weights into memory; one maintainer; its own downloader |
   | hugot with GoMLX (Apache-2.0) | 0.4–0.6 s | 470 MB | A 43 MB program |
   | goformer (MIT) | 0.34 s, without a search | 266 MB | Takes the mean of the tokens where this model needs the first: other vectors (cosine 0.93) |
   | Go's `simd` package | | | Behind an experiment flag that release builds turn off |

   The file is checked against its SHA-256 at the download, and again when its size, times or inode differ from the
   last check. A file cut short while it is mapped is an error, not a crash. Before every batch
   of vectors is stored, and after the question's, the mapped file is compared with the checked one again: a file that
   changed during a long run stops it, and none of its vectors are kept.

   Packing a vector into signed bytes keeps it within 0.0004 of itself by cosine; between two different vectors the
   cosine moves by up to 0.0023. On the trial's questions both gave the same score.

   *If our own forward pass becomes a burden*, rembed is the replacement: it gives the same vectors for more memory.

8. **The network is used once**, by the background process, for the model. Words are searchable without it.

9. **A search has a time limit.** New messages are searchable by words in the same command. Their vectors follow
   for up to 2 seconds per search, counted from its start, and the search says what is missing. The background process goes
   on; without it, the next search does, and only then a transcript omp rewrote is read whole, to know what is gone.

10. **A process of the person's stays in the background.** This replaces "nothing resident". Without it, the first
    reading ends with the terminal, and what is new waits for searches that each stop after 2 seconds. A single search
    gains little: 107 ms against 117 ms with 10,000 messages. It is hep itself, one
    process per person, started by the first search and again by any search that finds none.

    *Apart from the terminal.* hep detaches itself: `systemd-run --user --scope` where the person's systemd answers, else
    `setsid`, both after a double fork, with closed descriptors, `/` as directory and a short list of variables. Tried
    here: when a systemd scope or service is stopped, everything in it ends, whatever `setsid`, tmux or screen
    did; only a unit of its own stays. When the person's last session ends without linger, or with
    `KillUserProcesses=yes`, it ends as well, and hep does not change either setting. macOS uses `setsid`; no check runs
    there.

    *Exactly one.* A POSIX record lock on the PID file decides, not the number in it: the lock ends with the process and
    the kernel names its holder, so a signal never goes to a stranger, and nothing left by a crash blocks the next start.
    Commands that start it queue at a lock of the directory. A process whose PID file is gone or another one's ends
    itself, when it renews itself and once an hour: nobody could find it. Before Linux 5.11 a renewal also loses the lock;
    it is taken again then, or the process ends.

    *Its socket* is private to the person, asks the kernel who is at the other end, and answers only what the commands
    show. Nothing listens on the network. A process of another build is replaced, a newer release never by an older one,
    and only equal builds exchange questions and answers.

    *One of its goroutines writes.* An answer only reads, and has that one delete what is left out by now: two that write would
    wait for each other's lock, and take the other for a process that hangs.

    *It holds nothing longer than needed.* Each answer opens the database and reads the key anew. After 30
    seconds without work, and at once after a deletion, the process executes itself again with its lock and socket: that is the
    one sure way in Go to give back every text, key and vector that was in memory. Measured with 10,000 messages: 257 MB while it
    searches, 14 MB after; in 60 idle seconds no measurable CPU time and 2 context switches. `off` and `forget` go further: they
    end it, hold its lock while they delete, and let the next search start it.

    *Without it everything works.* If it can't start, the command answers itself and says so once. If it hangs, it can hold
    any lock of the database. So one limit holds for the process's answer and one for the command's own, whatever SQLite
    waits for, and a test stops the process at each of SQLite's locks.

11. **Profiles are apart unless linked.** One index holds all profiles, and each session knows its own. Every query is
    limited to the sessions the caller sees, including passages by number, copies in forks and the counts of `status`. This prevents
    accidents. It is no boundary against a program that runs as the person, which can read omp's own files; the documentation says so.

    What a caller sees comes from its harness's environment. In omp (`OMPCODE`) that is `PI_CODING_AGENT_DIR`, looked up
    among the profiles hep knows. omp also sets `CLAUDECODE`, so omp is asked first. A harness inside another one sees
    what both do. A person's own terminal sees everything, each line with its profile. What is neither has to name
    a profile, so that a scheduled agent doesn't get everything by default. omp's directories are looked for in the
    person's home alone: a variable of an agent's shell never adds a place to read. The history records which
    `history.yaml` it goes by, and a command with another one is refused: such a variable must not get around what is left
    out either. A person's file or history in the usual place is never passed by, not by the first command either. The history
    also records where the process keeps its files, so that no command misses it.

    What `forget` left out is in a plain file beside the history as well, from the start: neither `off` nor a new history
    may depend on a key, a credential store or a variable to know it. When it is lost, nothing is read until a
    person at a terminal has been told and says yes. A test runs every command with each of the variables changed.

12. **Other harnesses follow one by one**, each when hep can tell in its transcripts what the person typed from what was
    pasted, injected or printed by a tool. Their profiles are where they keep an account:

    | Harness | Profile |
    |---|---|
    | Claude Code | `claude/` and the directory in `CLAUDE_CONFIG_DIR`, else `claude/default` |
    | Codex | `codex/` and the directory in `CODEX_HOME`, else `codex/default` |
    | Pi | `pi/` and the directory in `PI_CODING_AGENT_DIR`, else `pi/default` |
    | OpenCode, Kiro, Gemini | `default`: no variable for a second account is known to us yet |

    Until then an agent in one of them sees nothing, unless `linked_profiles` gives its profile an omp one. hep recognizes Claude Code, Codex, Gemini and Pi by their
    variables, and not yet OpenCode and Kiro: a command there is like one from a script or, in a terminal, the person's.

## Consequences

- The binary grows by about 7 MB, most of it SQLite.
- What an agent reads goes to its model provider, as everything it reads does. The documentation says so.
- Vectors are compared one by one, and common words rank most of the history. With 140,000 passages, about a year of the
  owner's heavy use, a search took 0.7 s for a question of 10 words, 1.1 s for one of 26, and 2.2 s with the files
  dropped from Linux's cache.
- Whoever changes `internal/history/embed` must compare it with the real model again: a test fails until its recorded
  checksum is new ([development](../development.md#the-search-model-of-hep-history)).
- omp's transcript format is omp's own and can change. Unknown entries are not read, so a change shows as missing
  messages, never as tool output in the history.
- A transcript is read in the order of the file. If the person switched branches inside one file (`/tree`), what
  a passage "replies to" can be from the other branch.
