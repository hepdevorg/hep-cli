# ADR 0010: a private history of the person's own agent conversations

Status: proposed (2026-12-26). Sources: [planning#490](https://github.com/hepdevorg/planning/issues/490);
owner decisions of 2026-12-25 and 2026-12-26 (build it in Go on SQLite, for omp first, named `hep history`);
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

2. **A person turns it on, at a terminal.** `setup` names what is read, kept and downloaded and has no
   `--yes`, as with [ADR 0008](0008-dream-runs-on-your-own-connection.md). One omp profile, named; projects and
   sessions can be left out; that is recorded in the same transaction that creates the history. As there, an agent that
   drives the person's own terminal can still type `y`: the terminal requirement narrows this and does not rule it out.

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
   function, `Excluded.LeavesOut`, decides this for setup, `forget` and reading, from the list `status` shows, so that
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

   The file is checked against its SHA-256 at setup, and again when its size, times or inode differ from the
   last check. A file cut short while it is mapped is an error, not a crash. Before every batch
   of vectors is stored, and after the question's, the mapped file is compared with the checked one again: a file that
   changed during a long run stops it, and none of its vectors are kept.

   Packing a vector into signed bytes keeps it within 0.0004 of itself by cosine; between two different vectors the
   cosine moves by up to 0.0023. On the trial's questions both gave the same score.

   *If our own forward pass becomes a burden*, rembed is the replacement: it gives the same vectors for more memory.

8. **The network is used once**, by `setup`, for the model.

9. **A search has a time limit.** New messages are searchable by words in the same command. Their vectors follow
   for up to 2 seconds per search, counted from its start, and the search says what is missing. Reading stops between
   two messages of a session as well. A transcript omp rewrote is the exception: it is read whole, to know what is gone.

## Consequences

- The binary grows by about 7 MB, most of it SQLite.
- What an agent reads goes to its model provider, as everything it reads does. `setup` says so.
- Vectors are compared one by one, and common words rank most of the history. With 140,000 passages, about a year of the
  owner's heavy use, a search took 0.7 s for a question of 10 words, 1.1 s for one of 26, and 2.2 s with the files
  dropped from Linux's cache.
- Whoever changes `internal/history/embed` must compare it with the real model again: a test fails until its recorded
  checksum is new ([development](../development.md#the-search-model-of-hep-history)).
- omp's transcript format is omp's own and can change. Unknown entries are not read, so a change shows as missing
  messages, never as tool output in the history.
- A transcript is read in the order of the file. If the person switched branches inside one file (`/tree`), what
  a passage "replies to" can be from the other branch.
