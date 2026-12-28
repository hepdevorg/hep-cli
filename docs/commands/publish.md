# hep publish

[Command reference](../commands.md)

`hep publish` works with hepos Publish (hepf). Sign in with `hep login --env qa`,
store a scoped workspace key with `hep key store publish --env qa [--key-stdin]`,
or provide the key in `HEP_PUBLISH_API_KEY`, never on the command line. The variable wins over a
stored key, which wins over the sign-in. Remove the local key with `hep key remove publish --env qa`.
A `hep-v1-` key is refused unsent.

Every Document has an Access: `public` (anyone with the address), `workspace` (every Member of
the workspace) or `restricted` (its Viewers, named by email with `--viewer` and each a Member,
plus its Creator and the workspace's owners and admins). A new Document needs `--access`, and
nobody gets a default: an agent asks its person which Access to use before the first `push`.
After that, `push` takes no `--access`; the Creator, a workspace owner or admin, or an automation
key with `publish.write` changes it with `hep publish access`.

```sh
hep publish push q3-report ./site --access workspace --title "Q3 report" --tag finance   # folder with index.html or index.md
hep publish push notes ./notes.md --access restricted --viewer ann@example.com --viewer bo@example.com
hep publish push q3-report ./site --expected-revision 3   # exit 4 naming the current revision if it moved
hep publish access q3-report                       # Access, Viewers, Creator and the last change
hep publish access q3-report --access restricted --viewer ann@example.com   # replaces Access and every Viewer
hep publish ls --state all --tag finance           # slug, current revision, state, Access, address
hep publish history q3-report                      # every revision, newest first
hep publish fetch q3-report --revision 2           # q3-report-r2.zip; --output PATH, never overwritten
hep publish fetch q3-report@2/css/site.css > site.css   # one file of a revision (current without @N)
hep publish restore q3-report --revision 2         # republish revision 2 as the next revision
hep publish unpublish q3-report                    # its addresses answer 404 until published or restored
hep publish ls "revenue" --tag finance             # search: slug, title, address
```

`hep publish ls WORDS` searches the published Documents instead of listing them, so it takes no
`--state`, and with several `--tag` each must match; without words the last `--tag` counts. With `--json` a
search prints items with `slug`, `title`, `description`, `tags`, `current_revision`, `published_at`,
`url`, `preview_url` and `access`, and the list prints `document` and `revision` pairs. `hep publish push`
and `hep publish ls` print each Document's address, to open in a browser (`--state all` lists unpublished
ones too).

`hep publish fetch SLUG/PATH` writes that file's bytes to stdout, also with `--json`; `--output` saves
them to a new file instead. `SLUG@N` and `--revision N` say the same thing: give one of them.

Each revision carries its own title, description and tags: `push` keeps the current
revision's for any of `--title`, `--description` and `--tag` left out.

Exit codes: `2` invalid input (a missing path, a file that is not `.html` or `.md`, an invalid
slug, bundle or metadata; a new Document without `--access` (`access_required`), `--access` on an
existing one (`access_on_existing_document`, naming `hep publish access <slug> --env <env>` as
`next`), an `--access` other than `public`, `workspace` or `restricted`, `restricted` without a
`--viewer`, `--viewer` without `--access restricted` or not a plain email (all refused before
any request), an Access the API refuses (`access_invalid`), a Viewer who is not a Member
(`viewer_not_member`, listing the emails)), `3` not found, `4` a revision conflict or a slug
another workspace owns (`slug_taken`), `5` sign-in or key refused, or Access changed by someone
who is not the Creator, a workspace owner or admin, or an automation key with `publish.write`
(`access_change_forbidden`), `6` Publish off in the workspace, the workspace still being set up,
or a Document taken down. With `--json`, a refusal on stderr also names the API's `problem` code.

Run the fixtures with `go test ./internal/cli -run '^TestPublish'`.
