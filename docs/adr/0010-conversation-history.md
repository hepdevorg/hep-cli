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
   sessions can be left out.

3. **Little is kept.** What the person sent, pasted and answered, and the text an assistant ended with
   (`stopReason: stop`), from main sessions. omp marks what the person sent with `attribution: user`; everything else is
   injected. A form that timed out was submitted by omp and is not the person's answer. Pasted text is kept apart
   from the person's words.

4. **Secrets are masked before the first write**, by `internal/redact`, the list `hep`'s configuration diffs use.
   It prefers masking a harmless word to keeping a secret. It is not complete, and the documentation says so.

5. **One encrypted SQLite file, without cgo.** `github.com/ncruces/go-sqlite3` (MIT) with FTS5 and its Adiantum file
   layer. A random key per history in `internal/credentials`. The text is stored once; the word index refers to
   it. Vectors are 384 signed bytes, all compared in Go: a vector index would add a part to delete from.

   *Limit:* this protects a copied file or a backup without the key. It does not protect against programs
   running as the same user: they can ask for the key as hep does, or read omp's own files. Without a credential
   store the key is a file beside the person's other files, so a backup of the home directory has both. Adiantum
   does not authenticate: a changed file is not detected as such, and several copies show which blocks changed.

6. **Deletion is finished or reported as unfinished.** SQLite's `secure_delete` and FTS5's `secure-delete`
   overwrite text, words and vectors; then the write-ahead log is copied and cut to nothing
   (`wal_checkpoint(TRUNCATE)`). Another process reading at that moment blocks it: the command exits `blocked`
   and the next one finishes. FTS5's contentless-delete tables do not support this and are not used. What a
   file system or an SSD keeps of overwritten blocks is out of reach, and encrypted. A session whose transcript is gone is
   forgotten; one that omp archived or moved is not. If omp's directory can't be read, nothing is.

7. **The model runs in hep.** BAAI/bge-small-en-v1.5 (MIT), 384 dimensions, float32, pinned by revision, size and
   SHA-256. `internal/history/embed` is our own BERT forward pass over the mapped file, with one assembly kernel each for
   amd64 (AVX2, FMA) and arm64 (NEON) and plain Go elsewhere, chosen at run time.

   | Considered (one question, new process) | Time | Memory | Why not |
   |---|---|---|---|
   | rembed (Apache-2.0) | 0.5 s | 376 MB | Copies BERT weights into memory; one maintainer; its own downloader |
   | hugot with GoMLX (Apache-2.0) | 0.4–0.6 s | 470 MB | A 43 MB program |
   | goformer (MIT) | not run | | Unmaintained since its first day |
   | Go's `simd` package | | | Behind an experiment flag that release builds turn off |

   The file is checked against its SHA-256 at setup, and again when its size, times or inode differ from the
   last check. A file cut short while it is mapped is an error, not a crash. A change of its bytes in the
   milliseconds between the check and the end of a search is not noticed; the next command notices it.

8. **The network is used once**, by `setup`, for the model.

9. **A search has a time limit.** New messages are searchable by words in the same command. Their vectors follow
   for up to 2 seconds per search, and the search says what is missing.

## Consequences

- The binary grows by about 7 MB, most of it SQLite.
- What an agent reads goes to its model provider, as everything it reads does. `setup` says so.
- Vectors are compared one by one. With 140,000 passages, about a year of the owner's heavy use, that took 0.1 s
  and the words 0.3 s: a search still took about 0.5 s.
- omp's transcript format is omp's own and can change. Unknown entries are not read, so a change shows as missing
  messages, never as tool output in the history.
- A transcript is read in the order of the file. If the person switched branches inside one file (`/tree`), what
  a passage "replies to" can be from the other branch.
