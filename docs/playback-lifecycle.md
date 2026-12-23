# Playback lifecycle

Reference contracts for the replacement:

* Request: submitted → rejected OR accepted/queued → selected → terminal.
  Admission has a bounded mailbox and queue. A caller cancellation before
  admission rejects; after acceptance it does not silently roll back a command.
* Attempt: opening → streaming → closing → terminal. Source-open, frame-read,
  transport-send and close failures remain distinguishable. Exactly one result
  and one terminal event are published after cleanup.
* Session: idle → active ↔ paused → idle/disconnected → closed. Only the owner
  mutates selection. Skip/removal bypass loop; completion may repeat; source
  exhausted source failures advance; stop clears; disconnect retains safely resumable queue state.
* Transport: disconnected → connecting → ready → failed/closing → disconnected.
  No attempt success implies human audibility; delivered frames mean output
  accepted complete packets.

Outcomes: completed, skipped, stopped, seeked, removed, disconnected, shutdown,
source_failure, encode_failure, transport_failure. Failure classification,
wrapped cause and recovery decision are separate from outcome. EOF with no
accepted audio is failure, even if subprocesses exited successfully. Process
nonzero exit after some audio remains failure with a nonzero delivered count.

The attempt has no retries. The session is the only recovery owner. Provider
auth/rejection is terminal; it must not trigger cookies, provider switching or
loop retries. Transport reconnect policy requires a finite attempt/time budget.

The one recovery outside the session belongs to the play command, before any
request exists. When `/play` receives a single-video link whose metadata lookup
fails as `unavailable` (for example an auto-generated "Artist - Topic" upload
refused to anonymous clients), the command owner looks up the video's public
title and author once, uses the first result of a search for them, and
queues that result only if it is a different upload. The private receipt names
the substituted title. If the lookup fails, the search fails, the metadata is
unusable or the search returns the same upload, the command fails with the
original `unavailable` error, exactly as without the fallback. There is one
fallback per command and it never chains. Playlist links, text searches and
every other failure category (authentication, throttling, unknown) never
trigger it. The first result is taken as-is: no duration or channel matching
is attempted, so the substitute can be a different recording. Both lookups run
inside the command's existing worker slot and deadline, and the search uses the
normal yt-dlp process budget.

The command owner keeps up to 64 non-live substitution results in memory for
five minutes from resolution. It checks the original upload on every play.
Only a fresh `unavailable` result with the same video ID and the same search
text from oEmbed can reuse a result. Reuse skips the search and leaves the
expiry unchanged. The requester, voice access and queue generation are checked
per command. The cache stores public metadata only and makes no guarantee
that a substitute is still available when playback starts.

A classified connection reset or network timeout after accepted audio—or a
mid-stream `acquire_http` `http_forbidden` after accepted audio—permits one
source resume per logical request. The track must have a known finite
duration and the delivered position must precede its end. The coordinator joins
the failed attempt, advances the offset by accepted 20 ms frames, and starts a
distinct attempt with the same request ID. The existing opener prefers a complete
cache entry when available; on a direct-HTTP failure it evicts the failed cached
URL, and on `acquire_http` `http_forbidden` it records a bounded direct-HTTP
bypass TTL so the resumed attempt falls back straight to `yt-dlp` subprocess
acquisition. Subprocess/extractor `http_forbidden`, authentication, throttling,
unknown failures, zero frames and live media do not qualify. A second failure
exhausts the budget and advances the queue. Stop/skip/shutdown override
recovery; seek and looping do not replenish this per-request source budget.

Cancellation is cooperative and propagated through every boundary. Output Send
must release the packet before returning and unblock on context cancellation.
Close stops/reaps any owned processes before returning. The session joins its
attempt before declaring shutdown complete. An established source/codec/transport
failure or natural completion is not overwritten by a later cancellation; the
requested control outcome still applies when cancellation caused the return.
Stop decides whether to retain voice from the actual terminal result and transport
cleanup state, so a failure during Stop disconnects broken transport instead of
being reported as a healthy stopped attempt. Completion already observed by the
owner wins over a later control. Tests exercise both orders and blocked cleanup.

## Implemented session controls

The session mailbox is 32 entries. Add admits a bounded batch atomically;
queue capacity is validated at construction (1–500). Display metadata has
per-field byte bounds. Snapshots copy the queue. Completed entries retain their
display positions until the queue drains, preserving the previous indexing.
Loop retries only successful completion. Skip/removal bypass loop; seek creates
a new attempt for the same request; disconnect/transport failure retain finite
seekable selection at its delivered position. Live/unknown-duration media ends
on interruption and advances, because safe seeking cannot be established.
The managed voice path supplies a new output through the finite reconnect policy
below. The fixture constructor requires an explicitly supplied output.

Pause uses a cancellation-aware notification gate, with at most one encoded
packet held. Session owns gain/ducking policy; codecs read an atomic gain value.
Speaking membership is capped at 256. Controls during a pending transition
receive busy, except stop and inspection; stop supersedes queue retention and
clears admitted requests after the attempt joins. A request Ticket settles once;
loop, seek and disconnect can generate several distinct attempts before then.

Play-command resolution is separately bounded (constructor limit 1–16 workers,
no pending queue). Each admitted lookup receives a command ID carried by every
resulting request/attempt. Stop/disconnect advance a session generation; a late
lookup cannot add tracks into a later generation, even if already reconnected.
Voice membership is checked again after lookup and compared to the owned channel
at admission. Closing the command service cancels and joins all accepted work
before sessions and sources are closed.

Source acquisition now validates canonical YouTube input before launching
yt-dlp, disables hidden config/retries, retains 16 KiB of stderr, kills the
extractor process group on cancellation and waits before returning capacity.
Each uncached attempt owns an 8 MiB compressed-byte ring, one acquisition worker
and one decoder feeder. Preparation waits for 256 KiB, successful source EOF or
two seconds after the first bytes. The 30-second startup budget includes process
admission, preparation and the first encoded packet. Open primes that packet and
ends the startup timer before returning, so a subsequent user pause cannot cause
a false startup timeout. A full ring backpressures acquisition without dropping
bytes. Long/live inputs can retain an extractor slot until playback consumes more;
short inputs release the slot as soon as the extractor is reaped.

One optional cache transaction consumes the same acquisition bytes. It never
launches a second extractor. Its process-wide single-writer reservation and
min(cache size, 256 MiB) scratch limit are independent of the committed cache
budget. Cache admission/write failure does not fail playback. Publication requires
source success and complete nonzero decoding; skip, cancellation, decode failure
or live media cannot publish. The reservation may therefore remain held through
playback. Cache leases remain owned until stream Close, including seeked replay.
Cancellation wakes both ring directions, interrupts I/O, reaps processes and joins
workers before returning. There is no background warming owner.

Finalization after stdout EOF is bounded to two seconds plus the subprocess
WaitDelay. FFmpeg receives a pipe with only the pipe protocol enabled.
Tests use a fake extractor executable and real FFmpeg. The v2 pipeline is wired
into production composition. A local live test confirmed partial YouTube audio
and human audibility, then exposed a source connection reset after 2,233 frames.
A subsequent live request resumed once after a reset at 203.980 seconds and
completed the remaining audio. The [October 12 rerun](rewrite/live-2026-10-12.md)
was reported successful and again exercised source recovery. Earlier stuttering
remains unexplained; accepted packets and local timings do not prove gapless
reception at the listener.

The [October 16 source probes](rewrite/provider-2026-10-16.md) completed MOTTO
and PANDEMONIUM through the new acquisition path without recovery, then replayed
all frames from cache. They used paced fake output, not Discord voice. Full album
listening and live reconnect/active-shutdown remain separate acceptance gates.
# Managed voice lifecycle

The guild coordinator serializes Connect/Disconnect after the preceding audio
attempt joins. Join has a 12-second budget; cleanup has a separate 3-second
budget. Stop keeps a healthy established voice connection but cancels an
in-progress join/recovery, rejects late success and cleans broken transport.
Disconnect always leaves voice. Session shutdown joins the transport operation
and performs idempotent cleanup. A voice adapter owns both the returned packet
output and the underlying connection.

Metadata commands reserve a slot in their session before resolution. At most 16
reservations exist; queue-drain disconnect waits for them, including a failed
lookup. Stop/disconnect still invalidate the admission generation immediately.
Reservations retain their admitting generation; superseded or duplicate lookup
cleanup cannot disconnect the healthy voice connection retained by Stop. Stop
also clears any earlier natural-drain intent held open by those reservations.
Transport failure retains a finite seekable request and permits at most three
reconnect attempts, with 0/1/2-second delays. Successful connection alone does
not reset this budget: repeated partial failures consume it too. A completed/advanced
request resets the budget. Exhaustion retains the queue and disconnects.
The bot's own observed voice channel decides recovery. A move to another channel
is followed (with work queued) or released (idle). Removal by someone else
(observed channel empty) is deliberate: it is handled as an intentional
disconnect, never reconnected automatically, and the queue is retained.

Discord acknowledges every leave the bot writes with the same empty-channel
voice state a removal produces, so the voice adapter
(`internal/discordvoice/leave.go`) marks each leave it writes while the bot is
still in a channel, and the runtime consumes the matching acknowledgement
(within 5 s, oldest first) instead of publishing a removal. That covers
Disconnect, the teardown before every Connect, a failed connect's cleanup, and
the leave the voice SDK writes after its voice socket closes. A leave written
after Discord ended the session (voice close 4014 disconnected, 4021 rate
limited, 4022 call terminated) or after Discord already reported the bot in no
channel is not marked: Discord's own empty voice state was the removal.

A voice socket that closes for any other reason (network failure, voice server
crash) while the bot was not removed is reported by the adapter when it
happens, as a **transport loss**, before its own Disconnect of that connection
returns. The bot was not removed, so an established connection recovers like a
move to the same channel: an interrupted attempt or a retained selection
reconnects within the bounded budget, and an idle bot with nothing queued
releases. A loss that arrives while a Connect is in flight is recorded and
applied to the connection if the Connect succeeds (the new socket can drop
before its result is applied); it is ignored in the other non-connected states.

Only an empty channel that no mark claims reaches the session, so it is a
removal by someone else (or a reconciled Gateway snapshot). During a connect
only the newest observation is judged: against the connection just established
on success, and on a failed reconnect a newest `""` ends recovery as a removal
without spending the remaining retries.

Residual limits, unverified live: a removal that lands within one Gateway round
trip of a leave the bot just wrote can be claimed by that leave's mark (the bot
may then rejoin on a recover); a leave written while Discord already considered
the bot absent, but before it said so, is never acknowledged and its mark can
claim a removal within 5 s; Discord documents 4014 for a voice server change
as well, and such a move is treated as ended rather than followed.

Idle timeouts take the same path as a removal: after `PAUSE_TIMEOUT_SECONDS`
(default 600) continuously paused, or `ALONE_TIMEOUT_SECONDS` (default 120) with
no non-bot member in the bot's channel, the session disconnects and keeps the
queue. A timer is armed only while its condition holds and restarts when it
stops holding; 0 disables it. Occupancy comes from the adapter's voice-state
cache; a member not known to be a bot counts as a listener.

### Voice connection state machine

The coordinator holds exactly one voice state (`internal/session/voice_state.go`).
Each state carries only its own data, and `voiceEvent` is the only code that
changes it. The per-request recovery budget lives outside the states because it
outlasts them. A reconnect keeps it, and only advancing the queue or an explicit
join resets it.

```mermaid
stateDiagram-v2
    [*] --> Disconnected
    Disconnected --> Connecting: join
    Connecting --> Connected: connect ok (then judge newest observation)
    Connecting --> Releasing: connect failed
    Connected --> Lost: moved or transport lost, attempt running
    Connected --> Backoff: moved or transport lost idle with queued work / output transport failure
    Connected --> Releasing: kicked ("") / idle timeout / moved or transport lost idle, nothing queued / Disconnect / drained / exhausted
    Lost --> Lost: moved again (retarget) / stop or Disconnect (release=true)
    Lost --> Backoff: attempt joined, work queued
    Lost --> Releasing: kicked / attempt joined after stop, or idle after a loss during another control
    Lost --> Disconnected: attempt finished on its own, nothing queued (drain releases)
    Backoff --> Reconnecting: retry timer
    Backoff --> Backoff: moved (retarget)
    Backoff --> Releasing: kicked / stop / Disconnect / drained
    Reconnecting --> Connected: recover ok (then judge newest observation)
    Reconnecting --> Backoff: recover failed, budget left
    Reconnecting --> Releasing: recover failed, budget exhausted or removed ("" newest)
    Connecting --> Releasing: stop / Disconnect (abandoned connect must report)
    Reconnecting --> Releasing: stop / Disconnect (abandoned recover must report)
    Releasing --> Disconnecting: no attempt running and no abandoned connect
    Disconnecting --> Disconnected: Disconnect returned
```

* **Disconnected** — nothing held or owed; a queue and resume position may be retained.
* **Connecting / Reconnecting** — a join's or recovery's `Connect` is in flight.
  Observations are recorded, not judged; only the newest is judged, against the
  connection just established. A recover that fails with a newest `""` (a
  removal) releases instead of retrying. A recorded transport loss applies
after a successful connect. The
  join is acknowledged only if still connected.
* **Lost** — moved away or transport lost while an attempt runs. A control pending at the move
  keeps its outcome. The next state is decided after the attempt joins. A stop
  or Disconnect in the meantime sets `release`.
* **Backoff** — waiting 0/1/2 s before the next of three recovery attempts.
* **Releasing** — a Disconnect is owed. It waits for the running attempt to
  join, and for an abandoned connect or recover to report. That late success is
  discarded and the join gets `ErrSuperseded`.
* **Disconnecting** — `Disconnect` is in flight.

Shutdown from any state cancels and joins in-flight transport, rejects a
pending join with `ErrClosed` and calls `Disconnect`. Snapshot projections:
`Connected` is the Connected state. `Connecting` means a connect or recover is
in flight, including one abandoned by Releasing. `Recovery` is `voice_reconnect`
during Backoff or a recover, and `voice_exhausted` when the budget is spent and
the session is not connected. Voice work makes `Busy` true in every state except
Disconnected, Connected and Lost; Lost always has a running attempt. Users in
the channel may control the session while it is Connected, in Backoff, or has a
connect in flight. The stream-slot lease is kept in those same states.

After the failed attempt joins, its accepted frame count advances that attempt's
offset by 20 ms per frame, including after a nonzero seek. Request identity is
retained; every resume gets a distinct attempt identity and terminal event.
Intentional disconnect uses the same position accounting but never automatically
reconnects. At or beyond declared duration, settle the interruption outcome and
advance even if repeat is enabled; do not pretend an interrupted source completed.
Live/unknown-duration tracks also settle and advance instead of replaying.
Stop supersedes pending recovery; other racing controls retain the first accepted
transition. Delivered means transport acceptance, not human audibility.

The output media clock uses successful Write completion time. Ordinary timer
jitter preserves phase; a delayed successful write or long pause rebases the
next packet so it cannot immediately catch up in a burst. Native write deadlines,
cancellation and the concurrent Close join barrier remain unchanged.

Session Changes notifications have capacity one and coalesce. Inspect does not
produce another notification. These are UI hints, not terminal accounting;
Engine remains the authoritative attempt-result owner.

Control cancellation returned as the attempt's explicit cause (including a
wrapped cause) is recognized during open, read, send and cleanup. Unrelated
errors remain failures even if they race cancellation. The extractor's signal
exit after owned cancellation is expected teardown, while an observed nonzero
normal exit, acquisition read error or finalization deadline remains a source
failure. Close joins the extractor and releases scratch/cache/process resources
before the one authoritative terminal result is emitted.
