# Resume command

Resume allows to continue the archive where you left off.

It may be useful in the following situations:
- Slackdump crashed or was interrupted;
- You want to add data to an existing archive.

Please note that archive must be in database format (default for "archive"
command).

### Resuming Export, Chunk, or Dump formats.
If you want to resume a Slack Export, Chunk, or dump formats, follow these
steps:

1. Convert it to database format first:
    
   ```plaintext
   slackdump convert -format database <your-export .zip or directory>
   ```

   This will create a new directory with Slackdump database, i.e.
   `slackdump_20241231_150405`.
2. Resume the archive:

   ```plaintext
   slackdump resume slackdump_20241231_150405
   ```

   This will continue the archive where you left off.
3. When Slackdump finishes, the archive will be updated with the
   latest data.  Convert it back to the desired format:
   ```bash
   slackdump convert -format <your-format> slackdump_20241231_150405
   ```

### Discovering new channels.

Use `-refresh` to discover additional channels while resuming an existing
archive. Add `-member-only` to skip newly discovered public channels that you
have not joined:

```plaintext
slackdump resume -refresh -member-only <archive>
```

The membership filter applies to newly discovered channels. Channels already
in the resume list are still processed, even if you are no longer a member.

Exclusions still apply with `-refresh`.  If they remove every channel from the
resume list, `-refresh` continues with the discovered channels minus the
excluded ones; without `-refresh`, Slackdump stops with a "nothing to do"
error.

### Discovering thread activity with Slack search.

Both search modes use Slack's `is:thread` search in archived and explicitly
included channels, taking precedence over `-threads` within that scope.

- `--search-thread` fetches every thread discovered by search. Use it when
  you want to refresh all discovered threads or backfill their files with
  `-files=true`.
- `--search-thread-changed-only` reduces repeat fetches during overlapping
  runs by skipping threads whose hits all match the archive. The flag enables
  search by itself and applies when both flags are set.

Changed-only mode compares each hit with the newest ordinary thread copy of
the same message in the same channel and thread. It uses the Slack SDK's
decoded text, blocks and attachments. Text must match exactly. Blocks and
attachments must match in structure and order. Absent and empty lists match
at the top level of blocks and attachments. A difference, a missing copy, or a
newest copy from an unfinished session triggers a fetch. A usable parent is a
non-placeholder copy with a real reply in the same ordinary thread and finished
session. Both records must come from the same kind of thread retrieval, either
direct or discovered through channel history. Fields omitted by Slack search
can cause another fetch when the archive has content for them.

In either mode, Slackdump fetches each selected thread once, from its parent
through the exclusive end, and writes the parent and replies from Slack's
thread API to the archive.

The UTC start is inclusive. Set it with `-time-from` or let Slackdump use the
earliest channel resume start in the search scope.
For an archived channel, the resume start is the timestamp of its latest
message from a completed history fetch, minus `-lookback` (seven days by
default). Specifying a channel on the command line replaces its archived resume
start with the date you supply, if any. Channels without a date share the search
window. If the scope has channels but none has a date, supply `-time-from`.
The UTC `-time-to` is exclusive and defaults to the time Slackdump started.

Slackdump searches the full window and splits at UTC midnight boundaries when
the first page reports at least 10,000 matches or 100 pages. Reaching page 100
also triggers a split. If a capped window has no interior UTC midnight,
discovery fails. Slackdump filters hits by the original message timestamp,
so edits to posts outside the window can be missed. A reply in the window
can lead to a parent older than the window.

Channel history and canvas discussions still resume. Channel exclusions and
`-skip-stale-channels` limit discovery. An explicit channel can override the
stale filter. For channel history, `-time-from` serves as a fallback for
channels without their own start. Threads specified by link retain their usual
bounds and `-skip-complete-threads` policy. Search-discovered roots bypass
`-skip-complete-threads` and `-skip-stale-threads`. Channels added by
`-refresh` outside the initial search scope use ordinary history-based thread
discovery. This includes channels that `-refresh` adds back after the stale
channel filter skipped them.

Choose overlapping windows to account for indexing delays. Replay a failed
run with the same explicit bounds. Discovery runs before the archive session
starts. A failed search-discovered thread fetch leaves the session unfinished,
and Slackdump starts discovery again on replay.

```bash
slackdump resume --search-thread-changed-only -time-from 2026-11-12T00:00:00 \
  -time-to 2026-11-19T00:00:00 /backups/myworkspace
```

To refetch all threads discovered for those bounds, use `--search-thread`
alone. Both modes rely on Slack indexing, visibility, and retention, so
missing search hits and deletions can go undetected. Changed-only mode can
also skip changes confined to files or other metadata.

### Deduplicating resume overlap.

Resume uses a lookback window to avoid missing edits, replies, and other
late-arriving changes. This can re-fetch unchanged entities that are already in
the archive. Use `-dedupe` to remove identical duplicate messages, users,
channels, channel users, files, and now-empty chunks after a successful resume:

```plaintext
slackdump resume -dedupe slackdump_20241231_150405
```

Deduplication runs only after resume finishes successfully. If it stops partway
through a large archive, run `slackdump tools dedupe -execute <archive>` to
continue from the last committed batch. Starting another backup can invalidate
that checkpoint. To preview the remaining work, use `slackdump tools dedupe`.

### Skipping complete threads.

When `-threads` is enabled, resume normally re-fetches every known thread in
the lookback window. Use `-skip-complete-threads` to skip a thread when the
database already contains the parent message plus the number of replies
reported by Slack:

```plaintext
slackdump resume -threads -skip-complete-threads <archive>
```

This is faster for append-only archives, but it will not detect edits or
deletions inside a thread that already appears complete. Direct thread resume
items are still kept; the complete-thread check runs after the first successful
`conversations.replies` page so Slack's current `reply_count` is available.

### Skipping stale entities.

Long-lived archives accumulate channels and threads that have not received any
new activity for weeks or months. Resuming such archives spends most of its
wall-clock time fetching the first page of `conversations.replies` for
thread parents that will never get another reply, which also burns
rate-limit budget on `conversations.replies` and is the most common cause of
Slack 429 retries during resume.

`-skip-stale-threads` and `-skip-stale-channels` filter dormant entities out
of the entity list **before** any API call fires. Both flags accept an ISO
8601 duration (e.g. `p21d`, `p7d`, `p2w`) and default to disabled when not
set:

```plaintext
# Skip threads whose latest reply is older than 21 days; channels untouched.
slackdump resume -threads -skip-stale-threads p21d <archive>

# Skip dormant channels in addition. Pair with a periodic full-sweep run
# (e.g. a daily cron without the skip-stale flags) so dormant channels
# are still revisited and resurrections are surfaced.
slackdump resume -threads -skip-stale-threads p21d -skip-stale-channels p21d <archive>
```

The two flags are independent. Skipping stale **channels** is the more
aggressive trade because brand-new top-level messages in a skipped channel
will not be picked up until that channel is included again — pair with a
periodic full sweep. Skipping stale **threads** is conservative: dormant
thread parents are very unlikely to receive new replies, and a full sweep
will still catch them.
If stale filters skip every resume candidate, resume exits successfully as a
no-op before setting up a Slack API session.

__NOTE__: Resume is in beta and may not work as expected. Please report any
issues on GitHub.

Use `-progress` to show channel and thread progress on stderr. The panel appears once fetching starts and is redrawn every `-progress-interval` (default `5s`; it must be positive). Log messages, including Slack rate-limit notices, print as usual above the panel; the per-item `stream` messages it replaces are logged at debug level. With `-log`, the file receives the full log as usual, and messages at info level and above also appear on the terminal. `-log` must point to a file other than stderr, and `-log-json` needs such a file, as the log cannot share the terminal with the panel. When stderr is not a terminal, only a final summary is written at the end of the run.
