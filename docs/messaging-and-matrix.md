# Rooms, messaging and the Matrix client API

The server stores every conversation itself: rooms are entities in the entity tree, and everything said in a room is a row in one PostgreSQL table. There is no Matrix homeserver behind it. The server exposes a subset of the Matrix client-server API under `/_matrix/client` as a translation layer over those rows, so that stock Matrix clients (Element Web, Element X, Element Classic on Android) and the platform's own web client can all read and write the same rooms.

This page describes what a room is, who participates in it, how messages, reactions and attachments are stored, how history and sync work, and which Matrix endpoints exist and how a request is admitted.

| Concern | Where it lives |
|---|---|
| Tables, triggers, declared message kinds, authorization rows | `db/schema.sql` |
| Use cases (send, edit, react, create conversation, sync reads) | `internal/app/native_*.go`, `internal/app/conversation_*.go` |
| Matrix wire shapes, ID codec, route table, error envelope | `internal/adapter/matrixclient/` |
| SQL for rooms, rosters, sync and writes | `internal/adapter/postgres/queries/native_*.sql`, `conversation_*.sql`, `matrix_*.sql` |
| Matrix login, device management, media routes | `internal/adapter/http/matrix_*.go` |
| Composition and listeners | `cmd/core/main.go`, `cmd/core/matrix_*.go` |
| Typing store | `internal/adapter/redis/native_typing.go` |

## Rooms

A room is an entity of type `room` with one row in the `room` table. Like every entity it has exactly one parent (`entity.parent_id`), and the parent decides what the room is for.

| Room kind | Parent entity | Created by |
|---|---|---|
| `comments` | a post (including forum discussions and calendar events, which are posts) | the post-creation path, `internal/app/content_create.go` |
| `updates` | a space | the space-creation path, `internal/app/create_space_template.go` |
| `direct` | the platform's `messaging` entity | `ConversationService.CreateConversation` |
| `group` | the platform's `messaging` entity | `ConversationService.CreateConversation` |

`comments` and `updates` rooms are *content rooms*: they belong to a piece of content and follow it. `direct` and `group` rooms are *conversations*: they hang under the single `messaging` entity, which is a child of the platform.

The `room` table is small. Beside the kind it keeps `pair_key` (direct rooms only), two summary columns, `message_count` and `last_message_at`, which the write path maintains in the same transaction as the message, and `change_tx`, the transaction that last changed what a sync shows of the room without writing a message (see [Sync](#sync)). A room has no Matrix ID or alias column; both are derived from the room UUID (see [Matrix identifiers](#matrix-identifiers)).

A direct room is unique per pair of actors. `pair_key` is the two actor UUIDs sorted and joined with `:` (`conversation_pair()`), a partial unique index enforces one direct room per pair, and a trigger makes the kind and the pair immutable.

### Rooms in the Matrix room graph

Matrix clients see a tree of spaces and rooms. The server computes that tree from the entity tree on every read; nothing about it is stored.

- Entity types whose type configuration sets `messaging.matrix_space` appear as Matrix spaces (`m.room.create` with `type: m.space`). In the shipped configuration these are `space`, `knowledge_base`, `forum` and `forum_category`.
- Every `room` row appears as a Matrix room with a timeline.
- Entities between a room and its nearest space ancestor (a post, for example) are collapsed: the room's `m.space.parent` points at the nearest readable, joined space above it, and that space lists the room in `m.space.child`.
- A content room also carries an `io.alkemio.room_context` state event naming its owning space.

The projection query is `internal/adapter/postgres/queries/native_projection.sql`. Hierarchy, room state and search read this graph room by room under the reader's current `READ`; sync serves only the reader's conversations and the rooms the client names (see [Sync](#sync)). Every read names its scope: a root, explicit IDs, or the reader's conversations plus named rooms. A projection naming none is refused, so no read evaluates every room and space on the platform.

## Participants

Who is in a room depends on the kind of room.

### Conversations: explicit members

Membership of a `direct` or `group` room is a `credential` row: actor, room, and the role `admin` or `member`. Creating a conversation inserts the room and grants the credentials in one transaction.

| | Direct | Group |
|---|---|---|
| Members | exactly two | creator plus 1 to 99 invitees (100 at most) |
| Roles at creation | both `admin` | creator `admin`, invitees `member` |
| Name, topic, avatar | none; clients show the other party | each optional; a name is 3 to 128 characters |
| Second room for the same pair | refused while the creator is still a member; if the creator had left, the existing room is rejoined | not applicable |

Creation requires `CREATE` on the `messaging` entity, and every invitee must be an actor. For a group, an invitee on whom the creator does not hold `CREATE_MESSAGE` is left out silently. That check is the recipient's own contact rule, so an actor who does not accept messages from the creator cannot be put in a group by them. A direct conversation whose one invitee fails the check, or a group left with no invitee, is refused. A creator may act on behalf of another actor (`onBehalfOf`) when a delegation allows it.

After creation, group membership changes through the moderation operations: invite, kick, ban, unban, and power-level changes need `GRANT` on the room; rename and avatar change need `UPDATE`. Every operation also needs `READ`. An invite repeats the recipient contact check and the 100-member cap. In a direct room the only permitted operation is re-inviting the other member of the pair after they left. An actor who holds `GRANT` on the room cannot be kicked or banned. A power-level write must repeat the room's fixed thresholds unchanged and list the system user at 100; the only thing it can change is a joined member's level, to 0 or 100, which sets the member's role to `member` or `admin`.

Adding a member, and a member rejoining, appends a `member` record with `membership: join`. Leaving deletes the caller's own credential and appends one with `membership: leave`, so other members' clients learn about it from the timeline. A ban is recorded the same way with `membership: ban` and stays visible after the credential is gone; an unban appends `leave`.

A member mutes a conversation with its room push rule (`PUT /v3/pushrules/global/override/{roomId}`), which Element's own mute control writes; "mentions only" and "all messages" are the room's other rule (`…/global/room/{roomId}`). Leaving, being kicked or being banned removes the rule. What muting silences is described in [Mentions](#mentions) and in [Events, notifications and search](events-notifications-search.md#notifications).

### Content rooms: inherited participation

Content rooms have no membership rows. Access comes from the authorization verdict on the room, which the room inherits from its parent content:

- Any signed-in actor who can `READ` the room is treated as joined. There is nothing to join or leave.
- The roster a client sees for a content room is derived: the viewer, the actors who have posted a message in the room (unless a later `leave` record says otherwise), and the actors who hold `DELETE_MESSAGE` there through a credential. Inactive actors are left out.
- An anonymous viewer of a publicly readable room sees only the senders of the events on the page it is reading.

The roster query is `internal/adapter/postgres/queries/native_membership.sql`.

### Privileges and power levels

The rules below are rows under `db/seed/rules/` (`grant_rule`, `inheritance`, `implication`), each with the condition shown. [Authorization](authorization.md) explains how they are evaluated; this table only lists what they give a room.

| Source | Effect on a room | Condition |
|---|---|---|
| Credential `member` on the room | `READ`, `CONTRIBUTE` | none |
| Credential `admin` on the room | `READ`, `CREATE`, `CONTRIBUTE`, `UPDATE`, `GRANT` | none |
| Credential `admin` on the room | `DELETE` | a group room only; a direct room's admins never hold `DELETE` or `DELETE_MESSAGE` |
| The room's parent (its authorization source) | the privileges the parent hands down, except `GRANT` and `INVITE` | the parent is a space, a post or a document |
| The nearest forum above the room | the privileges the forum hands down, except `GRANT` | the room has a forum above it |
| `CREATE` or `CONTRIBUTE` | implies `CREATE_MESSAGE` and `CREATE_MESSAGE_REPLY` | the parent is the `messaging` entity or a space, or a post whose comments are enabled |
| `CREATE` or `CONTRIBUTE` | implies `CREATE_MESSAGE_REACTION` | none |
| `DELETE` | implies `DELETE_MESSAGE` | none |
| `CONTRIBUTE` or `UPDATE` | implies `FILE_UPLOAD` | none |
| The platform `support` role | `DELETE_MESSAGE`, on the room itself only | the room has a forum above it |

A direct or group room hangs under `messaging`, which is not one of the parents that lend privileges, so it inherits nothing: its access is its credentials alone.

Matrix power levels are not stored. `m.room.power_levels` is computed for each reader from current privileges (`internal/app/native_membership.go`):

| Condition | Power level |
|---|---|
| Holds `GRANT` in a conversation | 100 |
| Holds `DELETE_MESSAGE` | 50 |
| The viewer itself, able to read but not to send | -1 |
| Everyone else | 0 |

The thresholds are fixed: state changes, invite, kick and ban need 100; redacting others' messages and `@room` notifications need 50. In a Matrix space the level needed to send any event is 100, so spaces are read-only containers. In a direct room the level needed to redact the other party's message is 101, which nobody reaches.

## Room name, topic and avatar

A room's name, topic and avatar are its entity profile: `profile.display_name`, `profile.tagline` and `profile.avatar_file_id`. Matrix clients receive them as computed `m.room.name`, `m.room.topic` and `m.room.avatar` state events. Because they are computed per reader, a field the reader is not allowed to see is simply absent from that reader's state.

- A content room is created with the name of the content it belongs to.
- A group conversation gets its name, topic and avatar from `createRoom`, and later from `PUT …/state/m.room.name` and `PUT …/state/m.room.avatar`.
- A group's name, topic and avatar are independent: a group can be created with a topic or an avatar and no name, and an avatar can be set on a group that has no name.
- An empty name (`{"name":""}`, or only spaces) clears a group's name and keeps its topic and avatar. Clients then name the group after its members again, from the room heroes: for a conversation with no name, sync sends the heroes, which are up to five of the other active members, longest-standing first (a classic sync carries them as `m.heroes` and `m.joined_member_count` in the room summary), so each member sees the group named after the members other than themselves. Clearing a group that has no name succeeds and changes nothing.
- A direct conversation has no profile fields. Clients name it after the other party, which sync supplies as room heroes and in the `m.direct` account data.
- A room's profile may have no `display_name`, so a conversation can be nameless; every other entity's profile has one.

An avatar is an uploaded media item. Setting it re-points the upload's `link` row to the room with the role `mxc_avatar`, and superseded avatar links are removed in the same write. An `mxc_avatar` link is never pointed at another file: deleting the avatar's file removes it with the profile slot (#481).

## Messages

Everything that happens in a room is a row in `message`. The table is append-only in practice: an update trigger rejects any change to a row's headers, and the payload can change only through redaction or the erasure of a sender's content.

| Column | Meaning |
|---|---|
| `id` | UUIDv7; the Matrix event ID is derived from it |
| `scope_id` | the room (or, for contact messages, the recipient actor) |
| `kind_id` | the declared kind, a row in `attribute_type` with namespace `native` |
| `sender_id` | the acting actor |
| `origin_server_ts` | millisecond timestamp, unique and strictly increasing within a scope |
| `tx` | the writing transaction's `xid8`, used by sync |
| `relation_id`, `relation_kind` | the message this one refers to, and how |
| `reply_root_id` | the thread root, for threaded replies |
| `state_key` | set for keyed records: the member of a `member` record, the device slot of a `call_member` record |
| `owner_actor_id` | always empty: no write sets it (read positions live in `read_marker`), and room reads take the rows where it is empty |
| `media_file_id`, `media_locator_id` | the attachment, when there is one |
| `payload` | the kind's JSON body, validated against the kind's schema |
| `dedupe_key`, `request_hash`, `transaction_id` | idempotency for client retries; `transaction_id` is the client's own transaction ID, which only the device whose retry key it reproduces is told |
| `created_at` | wall-clock insert time; ordering uses `origin_server_ts`, not this |

Order inside a room is `origin_server_ts` alone. Each insert takes `greatest(now, max + 1)` for its scope, and a writer that loses the race for a timestamp reruns its transaction and orders after the winner.

### Declared kinds

| Kind | Purpose | Privilege checked on the room |
|---|---|---|
| `text` | plain or HTML message, an emote or a notice (`text_type`), optional mentions, optional reply or thread relation | `CREATE_MESSAGE`; `CREATE_MESSAGE_REPLY` for a reply or a thread reply |
| `media` | image, file, audio or video message | the `text` privilege and `CONTRIBUTE` |
| `replace` | edit of the sender's own `text` message | `CREATE_MESSAGE` and `CONTRIBUTE` |
| `reaction` | emoji reaction to a message | `CREATE_MESSAGE_REACTION` |
| `redaction` | removal of a `text`, `media` or `reaction` record, or of a `replace` record (an edit) when its original is a `text` by the same sender | `DELETE_MESSAGE`, or none beyond `READ` for the sender's own record; in a direct room only the sender's own record |
| `member` | `join`, `leave` or `ban` membership change in a conversation | written by the creation, invite, leave and moderation paths |
| `receipt`, `private_receipt`, `fully_read` | read position per actor, stored in `read_marker`, not as message rows | `READ` |
| `call_member`, `call_notify` | call signalling, when calling is configured | `CREATE_MESSAGE` |
| `contact` | a contact message addressed to a user or organization | not a room record; scope is the recipient |

Every write also requires `READ` on the room. In a direct room every write except a redaction additionally requires `CREATE_MESSAGE` on the other party, so the recipient's contact rule keeps applying after the room exists. The single admission query is `NativeMessageSendAllowed` in `internal/adapter/postgres/queries/native_message_write.sql`.

### Write path

All sends go through `NativeMessageService` (`internal/app/native_message_write.go`), whichever client made the request.

1. The caller must be an authenticated actor with a verified message identity (a Matrix device, or a trusted server-side sender). Anonymous actors cannot write.
2. The client transaction ID is required. It yields the row's `dedupe_key`, and a hash of the request is stored beside it; a retry with the same request returns the original event ID, and the same transaction ID with a different request is refused. The transaction ID is stored with the event (`message.transaction_id`). The device that sent the event receives it back as `unsigned.transaction_id` in sync, history, `/context`, threads, edits and search; other devices and readers never do.
3. Admission, insert, room summary update and any outbox rows (notifications, activity) commit together.
4. The event's canonical envelope (its IDs, sender, timestamp, type, content and state key; never `unsigned` data or bundles) may not exceed 65,536 bytes; a larger event rolls the write back (`M_TOO_LARGE`). Content keys Core does not read (`m.url_previews`, voice-note markers or a custom emoji's `com.beeper.reaction.shortcode`, for example) are kept in the payload's `extra` and served back as sent, and an edit keeps those of its `m.new_content`. A media `info` keeps its extra keys, but `mimetype`, `size`, `w` and `h` come from the file and the thumbnail keys are dropped. In comment rooms, user-authored text, captions, replies and edits also have a 2,000-character limit (`M_INVALID_PARAM`). This uses the composer's UTF-16 count and counts each mention by its displayed label.
5. An insert trigger issues `pg_notify('native_stream', …)` with the room, or with the owner for a private row, so waiting syncs wake on commit. A read marker write sends the same notification itself: the room for a public receipt, the reader for a private receipt or `m.fully_read`.

### Replies, threads and edits

- A reply names its target in `relation_id` with relation kind `reply`. The target must be an unredacted `text` or `media` message in the same room.
- A threaded reply also sets `reply_root_id`. The root must be a top-level `text` or `media` message of the same room, which the send admission query checks; a composite foreign key on `(scope_id, relation_id)` keeps a reply's target in the same room as the reply. Sending either needs `CREATE_MESSAGE_REPLY`, not `CREATE_MESSAGE`.
- An edit is a `replace` record pointing at the original. Only the sender can edit, only `text` messages can be edited, and a redacted message cannot be edited. Single-event reads (`/context`, `/event`) bundle the newest unredacted replacement in `unsigned.m.relations.m.replace`; timelines (`/sync`, `/messages`) carry every edit as its own event. An edit whose new body is blank after trimming is refused (`M_INVALID_PARAM`).

### Reactions

A reaction is a `reaction` record whose `relation_id` is the target message and whose payload holds the key (at most 500 characters). The same actor cannot add the same key to the same message twice (`M_DUPLICATE_ANNOTATION`). Removing a reaction is a redaction of the reaction record. Timeline events carry aggregated reaction counts per key.

### Redaction

A `redaction` record points at its target. An insert trigger then strips the payload of the target, and of every edit of it, down to its reference list, so the removed content no longer exists in the database. Matrix clients then receive the target with empty content and `unsigned.redacted_because`. A redacted edit also keeps its `m.relates_to`, whether it was removed on its own or with its original, so a client does not take it for a deleted message. Redacting a `text` or `media` message decrements the room's `message_count` and, if it was the newest, recomputes `last_message_at`. Redacting a `media` message also clears its file and locator references and retires the locator when no other message uses it.

### Mentions

`text`, `media` and `replace` payloads may declare mentions: a list of actor UUIDs and a room-wide flag. The kinds of actor that can be mentioned are set by `core.matrix.mentionable_actor_kinds` in `alkemio.yml` (default: user, organization, virtual_contributor, guest). The GraphQL query `mentionCandidates(room, prefix, …)` returns the actors eligible to read a room, filtered by name prefix, for a client's autocomplete. For a space's comment room, the nearest private space in its ancestry further limits suggestions to its current members. Open space trees and rooms outside spaces use the room-read scope.

Each message sent or edited in a direct or group chat that a member's push rules notify them of is one push to each of their live push registrations that takes it, as stock Matrix clients are pushed: the Alkemio app, a configured app (a VoIP app takes no messages, and an app's declared `push_types` apply), a browser and a Matrix pusher. Each gets it in its own form ([Events, notifications and search](events-notifications-search.md#push-devices)). The Alkemio app and browsers get a title and body naming the chat and its sender, with no message text. A configured app gets the structured keys its extension fetches the event with. A Matrix pusher's gateway gets the event and room ids, the owner's counts and a priority, with no title, tag or collapse field. It is tagged and collapsed by its room, so a device shows one notification per room that updates instead of a stack. An APNs push carries the room as `apns-collapse-id`. An FCM push carries it as its collapse key and, where the server sets the notification, as its Android tag. A browser's push carries it as the payload's `tag` for the service worker. Whether an update alerts again is the device's choice; the server keeps no quiet rule, size rule or traffic read. This is the user's decision of 2027-01-02, verbatim: '"What's left on the server: just the collapse key per room." sounds good!'. A chat has no push digest: the direct and group digests are e-mail only, and their push settings govern nothing. An event a mention rule decided (the reader named in `m.mentions`, an authorised room mention, or, in an event without `m.mentions`, the reader's display name, user name or `@room`) is labelled a mention on that one push: its purpose is `mention`, and for the Alkemio app and browsers its title is "You were mentioned". A keyword alone is no mention. An event that names the reader in `m.mentions`, or an authorised room mention, is labelled a mention whichever of the reader's rules notifies of it, the one-to-one rule included. This is the user's decision of 2027-01-02, verbatim: '"My recommendation: follow everyone else" yes'.

Mentioning a user in a group chat also notifies them at once in the app under "You are mentioned", naming the chat ("a group chat" when it has no name, and the in-app payload then carries no chat name). The mention sends no push or e-mail of its own, whatever those settings say: the message's push carries it. Only users are notified, and a mention in a direct room adds no in-app notice. Deleting the message removes its in-app notices and suppresses its pushes and e-mails not yet sent. Deleting an edit before its push is claimed suppresses that push, and the message it changed is not pushed in its place. A message of kind `m.notice` raises no notification in a comment or update room. In a direct or group chat the reader's push rules decide it: their default `.m.rule.suppress_notices` stops it, and a reader who turns that rule off gets it like any other message, its mention included, as the one push of the event. The e-mail digest counts a mentioning message like any other. A member who muted the group chat gets no mention notices from it; a muted comment or update room still sends them. Editing a message notifies the people its top-level `m.mentions` names, which Matrix clients fill with the newly mentioned only, under the same rules.

## Attachments

Attachments are ordinary files in the platform's file storage; a message refers to one, it does not embed it.

1. The client uploads to `POST /_matrix/media/v3/upload`. The response is an `mxc://<server>/<locator>` URI whose last segment is the UUID of a `link` row pointing at the stored file.
2. The client sends an `m.room.message` with `msgtype` `m.image`, `m.file`, `m.audio` or `m.video` and that URI. The server writes a `media` record with `media_file_id` and `media_locator_id` set and associates the file with the room.
3. Readers fetch bytes from `GET /_matrix/client/v1/media/download/{server}/{id}` or `…/thumbnail/{server}/{id}`. Each request is authorized for the requesting actor at read time (`matrix_media_access` in `db/schema.sql`).

The upload is limited by the platform's `message_media` upload flow (50 MiB in the seed, and a list of allowed MIME types); `GET /_matrix/client/v1/media/config` answers that size as `m.upload.size`. Only `mxc://` URIs of the configured server are accepted. A room's storage bucket and allowed MIME types come from the `room` entity type configuration; `comments` rooms are further limited to JPEG, PNG, WebP and GIF images (`internal/kind/room.go`). The media routes are served by the file service (`cmd/file`), which asks the core service for the verdict; the handlers are in `internal/adapter/http/matrix_media.go`.

## History and sync

### History

`GET /rooms/{roomId}/messages` pages a room's timeline in either direction, at most 1,000 events per page. The companion routes return a single event, an event with its surrounding context, the relations of an event (up to three levels deep), and a room's thread roots ordered by latest reply.

Pagination tokens are opaque envelopes signed with an HMAC key (`MATRIX_SYNC_TOKEN_KEY`). A history token is bound to the actor and the room it was issued for and is rejected anywhere else. Every page is authorized again at read time; holding a token grants nothing.

### Message search

`POST /v3/search` searches message text (`internal/adapter/matrixclient/search.go`, `internal/app/native_message_search.go`). It needs a signed-in Matrix session; an anonymous peek cannot search.

- **Request.** Only the `room_events` category is served, with `search_term`, `keys` limited to `content.body`, `order_by` absent or `recent`, a `filter` with `rooms`, `not_rooms` and `limit` (default 10, at most 100), and an optional `event_context` with `before_limit` and `after_limit` (default 5, at most 100 each) and `include_profile`. Any other field is refused.
- **Rooms searched.** With a `rooms` filter, the listed rooms the caller can read. Without one, the caller's direct and group conversations, the same rooms a sync naming no room carries. `not_rooms` narrows either set. Spaces are not searched.
- **Matching.** The term is matched against the message entries of the Elasticsearch index (see [Events, notifications and search](events-notifications-search.md#search)), newest first. The index returns ids only.
- **Admission.** Each candidate is read again from the database. It is returned only when its room is still one the caller may search, the message still exists unredacted, and the indexed text is that of its current revision. Events, context and sender profiles are rendered from the database; profiles are the senders' current ones.
- **Answer.** `results`, `highlights`, an approximate `count`, and `next_batch` when more remain. The `next_batch` token is sealed and bound to the actor and the query.

The index is kept current by the `search` consumer from `chat.message.changed.v1` (sent and removed messages) and `chat.message.text.changed.v1` (an edit, or the removal of one); notifications also consume the edit event, for the `mention` purpose and the chat event's push (an edit only; removing an edit pushes nothing). When Elasticsearch is not configured, is unreachable, or the search alias does not yet point at the current index, the route answers `503` with `M_UNKNOWN`.

### Sync

Two sync protocols are served from the same reads:

| Protocol | Endpoint | Used by |
|---|---|---|
| Classic sync | `GET /_matrix/client/v3/sync` | Element Web, Element Classic, the platform web client |
| Simplified sliding sync | `POST /_matrix/client/unstable/org.matrix.simplified_msc3575/sync` | Element X, Element Web with sliding sync enabled |

Every session, the platform web client's and a bearer client's alike, syncs one room set: the reader's direct and group conversations (the rooms where it holds a live `member` or `admin` credential) plus the rooms the client names.

- Classic sync names rooms with the query parameter `io.alkemio.rooms=<room ID>`, repeated once per room; an empty value names nothing.
- Sliding sync names them in the top-level request field `"io.alkemio.rooms": [<room ID>, …]`, which may be empty or absent. The rooms in `room_subscriptions` are added for that request, and the lists window over the whole set.
- A client that names nothing gets its conversations only. Stock clients such as Element therefore see direct and group chats, and no space or content room.
- A named room is served only while the reader can `READ` it. A malformed ID in `io.alkemio.rooms` is refused with `400 M_INVALID_PARAM` before anything is read; a `room_subscriptions` key that is not a room ID is ignored.
- The position (`next_batch`, `pos`) records the named rooms. A request naming a different set starts again from an initial sync instead of reporting rooms as left.
- Sliding subscriptions are not recorded. When a subscription ends, the connection keeps the room it was sent: the room leaves the lists and gets no further updates until it is subscribed or named again. A removal is sent only when the reader loses access.
- A sliding `pos` that is invalid, whose delivery record is gone, or that comes from another cluster or timeline is answered `400 M_UNKNOWN_POS`, and the client restarts without `pos`. A sliding request may hold at most 100 lists (names up to 64 characters), a `conn_id` of up to 16 characters and a `timeline_limit` of up to 1,000 (more is refused). A room's timeline in a sync, and a page of relations or threads, holds at most 100 events.
- `GET /v3/joined_rooms`, the `m.direct` account data and a message search without a room filter cover the conversations alone. Reads of a room by ID (history, events, relations, state, hierarchy, a search filtered to rooms) are not limited by the set; each is authorized on its own.

The sync position is a PostgreSQL snapshot, not a counter. Each response's `next_batch` seals the database's system identifier, its recovery timeline and `pg_current_snapshot()`. The next request returns the messages whose writing transaction (`message.tx`) was not visible in that snapshot. This is why each message records its `xid8`: a transaction that commits late is still delivered, because visibility, not insertion order, decides what is new. If the token comes from a different database cluster or timeline, a classic sync answers with a full state reset instead of an incremental page, and a sliding sync answers `400 M_UNKNOWN_POS`. The test needs the cluster's transaction counter to be past every stored `tx`; after a logical restore into another cluster it is not, until it is moved ([Restoring a database](development.md#restoring-a-database)).

An incremental read first lists, with one query on the `(scope_id, tx)` index of `message` and the `(room_id, tx)` index of `read_marker`, the rooms that have a row the client's snapshot does not show. Timelines and read markers are read only for those rooms: no other room can have anything new. Unread counts are read for every room the read reads, starting at the reader's room-wide receipt.

A classic sync that continues from its delivery record (below) builds the state of only the rooms that changed after its position, on its first read and on every woken one (#325). It lists the reader's direct and group rooms from the same live credentials the projection starts from. It reads again those with a row its position does not show, those with a change mark after it, and those its position was not served. The rooms the client names are always read. It keeps each other room as delivered and sends nothing for it but its typists. The joined members a kept room had when it was last read, which the delivery record holds, still count as the reader's presence peers, and its direct peer still counts in `m.direct`. A room recorded without those members, as records written before #325 are, is read again. A write that changes what a sync shows of a direct or group room without a message row marks the room in its own transaction: it sets `room.change_tx` to its transaction ID, which the read tests against the position's snapshot. `MarkRoomChanges` sets it, for the rooms it is given and for the rooms that show a given actor: where the actor holds a role, and where its ban names it, since a ban outlives the role and the room still shows the banned member. A profile patch, the avatar slot writer and parking mark the same rooms in their own statement. These writes are:

- a group's new name, avatar, member or power level;
- an actor's new display name, or a new, removed or deleted avatar, which marks every room that shows the actor;
- an actor's parking, which marks, in the statement that drops its roles, the rooms where it held them and the rooms its bans name, and its restore, which marks the rooms where its bans show it again;
- an actor's erasure, which marks every room whose messages from it it blanks, also rooms it left, since a blanked message counts as unread no more;
- a guest's upgrade to a user, which marks the rooms where the user then holds a role;
- the reader's own tags and `m.marked_unread` flag on a room.

A `message` row never changes its `tx` (`trg_message_identity`), so a change to a stored message reaches a client that holds it only through a new row, such as an edit or a redaction. An actor's erasure adds none: as with Synapse's erasure, which sends nothing, a client that already holds the actor's messages keeps its copy, and every later read gets the blanked bodies. Its mark brings the rooms' new unread counts. A migration that changes what the rules grant in these rooms marks the rooms it affects in its own transaction.

A membership change needs no mark, since it writes a member event. A mark wakes no sync. A full read runs for an initial sync, a classic `full_state=true`, a reconnect and a position whose delivery record does not match.

A sliding sync that continues from its delivery record keeps rooms in the same way (#22), so an idle poll reads no room state, roster or unread counts. It differs from classic in four ways:

- It keeps the direct and group rooms its connection already holds. Its request names them only so that a dropped subscription is not taken for lost access.
- It may keep any of the reader's direct and group rooms, also one the connection was never sent, and lists each kept room by its activity (`bump_stamp`). The read that finds the reader's rooms returns that activity too, so the delivery record holds none, and a poll that delivers a message leaves the record as it was.
- It reads a kept room again when a window selects it and the connection does not hold it as that window renders it: a window that newly shows the room, a deeper timeline, other required state, or a change in whether the account data or typing extension covers it. The record keeps a digest of each room's timeline limit, required state and those two extensions for this.
- A room outside every window keeps only its state keys in the record, not its depth or peers. It is kept while it stays out and read when a window shows it.

A direct or group room it reads again is always sent, with its unread counts and summary, since those can change without a new event: an erasure, the reader's own receipt, or a member's new name. The delivery record holds no copy of them. A named room outside those, such as a subscribed forum, is read on every poll and sent only when its state or timeline changed.

Each sync read runs inside one read-only repeatable-read transaction, so room list, authorization verdicts, rosters and timelines are mutually consistent. The transaction ends before any waiting begins.

At most `MATRIX_SYNC_DB_SLOTS` requests that read the conversation snapshot work at once, each holding at most one database connection. Such a request is a classic or sliding sync, or a read of the joined rooms, `m.direct` or a room's history, which share the sync's read path. It takes a slot for its admission by forward-auth, which the edge sends as a request of its own, and again for itself on the internal listener, and holds it until it answers. A sync gives its slot back while it waits for news and takes it again after a wake or the timeout, before it reads. A request runs its statements one after another, so the requests holding slots hold at most `MATRIX_SYNC_DB_SLOTS` connections between them. A request waits for a slot for as long as it lasts, with no timeout, and none is refused; a sync's admission waits as long as the edge keeps its forward-auth request open. With N = `DATABASE_POOL_MAX` (Core requires at least 2), the setting runs from half of N, rounded up, to N − 1, and defaults to N − 1, so one connection stays free for GraphQL and the rest of Core even in a wake burst or a reconnect storm. Core refuses to start with a value outside that range and never clamps it. The default is 15 for a pool of 16.

Long-polling works as follows. If a read finds nothing new and the client sent a timeout, the request registers its actor and the rooms of that read, and waits until a hint for one of them arrives or the timeout passes. When the timeout passes with no hint, it answers from the read it already has, and the next request starts from that read's position. Hints come from two sources:

- one process-wide `LISTEN native_stream` connection, fed by the message insert trigger, by read marker writes, by grants (a user's own syncs; for an organization or another non-user holder, the syncs of the users whose role on it acts for it: an organization's admins and owners, a space's admins and leads) and by membership and room-profile changes; a reader's mute tag, `m.marked_unread` flag, status message and show-online preference, a group's rename, avatar and power-level changes, and calls also send a hint naming the room or the reader. A new content room wakes no sync, since none holds it before its client names it; a new direct or group conversation wakes its participants' own syncs through their credential grants. Such a hint reads the snapshot again. Every (re)connection of the `LISTEN` connection wakes all waiting syncs once, and a waiter holds at most one pending hint, so hints coalesce and a stream hint replaces a pending typing-only one. A change that sends no hint, such as a peer's new display name, goes out with the next read;
- a Redis channel for typing changes, which names the room; such a hint wakes only the requests waiting on that room, and they read the current typists from Redis while the snapshot they already read stands.

The wait is capped by `MATRIX_SYNC_MAX_WAIT`. A lost notification is harmless: the timeout ends the wait with an empty, well-formed response and the client polls again.

Presence is not meant to wake syncs. An actor who comes online or goes offline wakes nobody. A sliding sync never ends its wait for presence: a change goes out with the next response, whether another event or the timeout brings it. A classic sync also answers when one of its reads finds presence changed. `PUT /v3/presence/{userId}/status` and the show-online preference wake only the actor's own syncs, as a mute does, because matrix-js-sdk finishes saving account data only when sync brings it back. They wake no peer. If a peer wake is ever added, it may reach only the waiting syncs of users who share a room with the changed actor and asked for presence, and at most once per interval for one connection.

What a sync response contains:

- joined rooms with their new timeline events, a `prev_batch` history token, and the state events that changed since the last response;
- rooms the actor left or lost access to, reported as left;
- account data: `m.direct`, plus a fixed set of client preferences (recent emoji, breadcrumbs, web settings, per-device notification settings, chat presence preference, custom chat folders `io.alkemio.chat_folders`). The position keeps a short mark per global account-data type, so a response carries only the events whose content changed; a sync without a position, a reset or `full_state` carries all of them. A global account-data `PUT` goes out with the owner's next response; only the chat presence preference wakes the owner's syncs;
- read receipts, fully-read markers and unread notification and highlight counts. Thread replies count in the room's numbers in both syncs, except when a classic sync asks for per-thread counts (`unread_thread_notifications`): it then gives each thread's counts on their own, and the room's numbers cover only the main timeline, as the Matrix spec says. An edit or a reaction is in the thread of the message it relates to, followed through at most three such links (a reaction to an edit, say), so that thread's receipt clears it; one of a thread root is in the main timeline, as the Matrix spec places them, and so is an event four links or more from any thread. Unread counts and receipts read that placement from one shared query fragment. A main-timeline receipt on an event of a thread is refused; a thread's receipt names an event of the thread, or its root or an edit or reaction of the root (which still count in the main timeline), and only while the root has at least one reply. Unread counts follow the reader's push rules (below): by default an `m.notice`, an edit, a reaction and a membership change count in no number, and each counts once the reader enables or changes the rule that silences it. A room the reader muted counts 0, as a Matrix server counts a room under a `dont_notify` override push rule; sliding sync sends the mute at once as its push rule (`m.push_rules`) and the zero with the room's next update. A room's notification level (mute, mentions only, all messages) is set and shown only as its push rule: room tags never carry it, and the tag route refuses its private tags;
- typing notifications and presence of room peers.

The one piece of per-connection state the server keeps is a *delivery record* per device and sync connection: the hashes of the state events already sent, and for a classic sync each direct or group room's joined members when it was last read, stored as a row of actor state in PostgreSQL. It lets the server send only state that changed, and report a room as left when the actor no longer reaches it. A browser session's record can resume a sync for seven days after its last write and never past the session's fixed end, the only expiry it stores; any other record expires after the device idle time (`device_idle`, 72 hours by default). A refresh of unchanged state writes only the record's timestamp. A sync whose position no longer matches its record gets a new record, which replaces the one the position named, and a background sweep removes expired records.

### Read position, typing and presence

- **Receipts and read markers** (`receipt`, `private_receipt`, `fully_read`) are rows of their own table, `read_marker`, one per room, reader, kind and category; its primary key keeps one row per key. A newer position moves that row in place and sets its `tx` again, so a sync position sees the move, and the write wakes the room, or the reader for a private marker. They are monotone: a marker that would move the position backwards, or not at all, leaves the row as it is, and a second tab writing the same key waits for the first, then moves the row only to a newer target. A receipt can cover the whole room (`unthreaded`), the main timeline (`main`), or one thread (`root:<root id>`); `m.fully_read` is room-wide. Each row holds its target's `origin_server_ts`, which unread counts compare without reading the target. A conversation reset keeps the room's markers, with its messages.
- **Marked unread** (`m.marked_unread`, Matrix v1.12) is the reader's own flag for a room, `{"unread": bool}`, a manual "mark as unread" that the reader's clients share. It is kept beside the room's tags and needs READ on the room. Classic sync and sliding sync's `account_data` extension deliver it as room account data, and a change wakes the reader's own syncs. It does not change the unread counts.
- **Typing** is ephemeral and never stored in PostgreSQL. It is kept per device: `PUT …/typing/{userId}` writes an expiring entry in Redis for the device of the request's access token, after checking the room's typing policy for the caller (the admission of sending a text message). A start without a timeout lasts 30 seconds, and a longer one is capped at `core.matrix.typing_timeout_max` (120 seconds by default). A stop clears only that device's entry. Sync delivers current typists to readers, each user once while any of their devices types. A request that changes nothing a sync shows is answered from Redis before that check and writes nothing: a stop by a device that is not typing, or a start while the device's stored expiry still lasts half the requested timeout, as a client renewing its typing every few seconds sends. Such a renewal is not re-authorized; the entry it would have refreshed expires by itself. Only a change of whether a user shows as typing publishes the room: their first typing device starting, or their last one stopping. An expiry publishes nothing; a waiting sync wakes itself at the earliest expiry among the typing devices of the typists it showed and reads the typists again from Redis, so a typist who leaves without a stop drops out when its typing expires.
- **Presence** comes from the delivery records, which all Core replicas share, so it needs no store and no write of its own. A connection counts as online, or as idle with `set_presence=unavailable`, until one minute plus `MATRIX_SYNC_MAX_WAIT` after its record was last written, or until its browser session ends. With `set_presence=offline` it takes no part. An online connection wins over an idle one, and an actor with neither is offline. A record is refreshed about once a minute, so `last_active_ago` is no finer than that.
  - `set_presence`, in classic sync's query or sliding sync's body or query, also takes MSC4532's `org.continuwuity.presence_v2.msc4532.active`, `…idle` and `…busy`, read as `online`, `unavailable` and `unavailable`, as ruma maps them. Any other value is refused with `400 M_INVALID_PARAM`, as Synapse does.
  - `PUT /v3/presence/{userId}/status` sets the actor's own status text, from `status_msg` or else MSC4532's `org.continuwuity.presence_v2.msc4532.status` object, and the mode of that device's connections until they sync again. It takes the same states. The show-online preference hides an actor from everyone.
  - An actor is visible to itself and to those who share a direct or group room with it as joined members. `GET /v3/presence/{userId}/status` reads one actor by that rule. An actor the caller may not see, whether or not it exists, answers `403 M_FORBIDDEN`, as Synapse does. The answer has the specification's fields and, when a status is set, MSC4532's `org.continuwuity.presence_v2.msc4532.status: {"msg": …}` beside `status_msg`, so ruma reads it with or without its `unstable-msc4532` feature.
  - Classic sync delivers `m.presence` events. A first sync, or one asking for `full_state`, sends every visible actor, offline ones included; later responses send only changes.
  - Sliding sync follows MSC4559, Sliding Sync Extensions: Presence, as ruma implements it behind its `unstable-msc4559` feature. Until the proposal is stable it uses the unstable key `org.continuwuity.presence_v2.msc4559.presence` in request and response, and `/versions` lists `org.continuwuity.presence_v2.msc4559` in `unstable_features`; once it is stable we switch to the key it names, `presence`. A request enables the extension with `"enabled": true` and may narrow it with MSC4508's `lists` and `rooms`; without them it covers every room of the request. The response is `{"user_ids": {"@user:server": {"presence": "online", "status": {"msg": "…"}}}}`, leaving out `presence` when offline and `status` when empty, and without `last_active_ago`, which the GET answers. Its states are the specification's `online`, `unavailable` and `offline`, not MSC4532's, since `/versions` does not advertise MSC4532. Its visible users are the actors the rule above shows who are joined to a covered room, so it never sends anyone the proposal's set (everyone joined to a covered room) leaves out.
  - Both protocols track what a connection was sent in the same way. Its position keeps a short mark per actor it sent as present, so a response from whichever replica sends only the actors whose mark changed. The mark stays when the actor is no longer visible, as MSC4559 requires, so an actor seen again is sent only a change. A sliding connection sends a user when first visible, unless offline without a status. A reused position gets again what it did not acknowledge; a new connection, or a sliding one after `M_UNKNOWN_POS`, starts over.
  - A position therefore grows with the distinct peers ever shown as present on that connection, by one short mark each (an 8-character key and a 1- or 5-character state, about 15 to 20 bytes once sealed). It travels in the request line as `since` or `pos`, so a deployment's edge must admit a line of that length.
  - One statement reads all visible actors together. A sliding sync runs it once per response, never for a wake that brings no response. A failed read fails the response rather than leave presence out.

## The Matrix client API

### Scope

The server implements the part of the Matrix client-server API that the supported clients use, and nothing else. It is not a homeserver: there is no federation, no room state resolution, no user registration, and no server-side end-to-end encryption support. `/_matrix/client/versions` advertises Matrix `v1.1` to `v1.11`. An authenticated request to an endpoint outside the subset gets `404 M_UNRECOGNIZED`, or `405` when the path exists with another method. `/versions` also lists `org.matrix.simplified_msc3575` and `org.continuwuity.presence_v2.msc4559` in `unstable_features`, and `org.matrix.msc4140` when calls are configured.

Target clients:

| Client | Authentication | Sync |
|---|---|---|
| Element Web | OAuth 2.0 bearer token (Matrix native OIDC) | classic or sliding |
| Element X | OAuth 2.0 bearer token (Matrix native OIDC) | sliding |
| Element Classic (Web, Desktop, iOS, Android) | `m.login.sso` then `m.login.token`, yielding the same kind of bearer token | classic |
| Alkemio Messenger (native app) | OAuth 2.0 bearer token, a declared client of its own; its token is also accepted on GraphQL (see [Identity and sessions](identity-and-sessions.md#core-managed-clients)) | classic or sliding |
| Platform web client | the platform session cookie | classic |

The clients are used unmodified. The platform web client runs a stock Matrix SDK against the same routes.

### Matrix identifiers

Every Matrix identifier is a typed UUID in a fixed text form, produced and parsed by one codec (`internal/adapter/matrixclient/ids.go`). Formatting needs no database lookup.

| Matrix identifier | Form | UUID of |
|---|---|---|
| User ID | `@<uuid>:<server>` | the actor (user, organization, virtual contributor, guest) |
| Room ID | `!<uuid>:<server>` | the room, or the space-like entity projected as a Matrix space |
| Event ID | `$<uuid>` | the `message` row |
| Media URI | `mxc://<server>/<uuid>` | the `link` row that locates the file |
| Device ID (web client) | `<uuid>` | UUIDv5 of the platform session ID |

`<server>` is `MATRIX_SERVER_NAME`. Parsing is strict: only the configured server name and the canonical lowercase dashed UUID form are accepted, so one identity has exactly one address. An identifier confers no permission; every use is authorized.

### Endpoints

All paths are under `/_matrix/client` unless shown otherwise. Legacy `r0` paths are rewritten to `v3` by the gateway's `matrix-wire-version` middleware ([gateway routing tables](architecture.md#gateway-routing)).

| Area | Endpoints |
|---|---|
| Discovery (no authentication) | `GET /.well-known/matrix/client`, `GET /versions`, `GET /v1/auth_metadata` (and its `unstable/org.matrix.msc2965` alias); `POST /v3/register` answers `M_FORBIDDEN` and any other method `M_UNRECOGNIZED` |
| Login | `GET`/`POST /v3/login`, `GET`/`POST /v3/login/sso/redirect`, `GET /v3/login/sso/callback`, `POST /v3/logout` |
| Session | `GET /v3/account/whoami`, `GET /v3/capabilities`, `GET /v3/account/3pid` (always empty), `GET /v3/thirdparty/protocols`; `GET /v3/devices` (the live device IDs only), which answers bearer clients only and gives a platform-session request `401 M_UNKNOWN_TOKEN` |
| Push | `GET /v3/pushers` and `POST /v3/pushers/set` (bearer clients only, as `/v3/devices`), `GET /v3/pushrules/[global/]`, `GET /v3/pushrules/global/{kind}/{ruleId}[/{attribute}]`, `PUT`/`DELETE …/global/override/{roomId}` (mute), `PUT`/`DELETE …/global/room/{roomId}` (mentions only, or all messages), `PUT`/`DELETE …/global/content/{ruleId}` (keywords), `PUT …/global/{kind}/{ruleId}/enabled` and `…/actions` |
| Sync | `GET /v3/sync`, `POST /unstable/org.matrix.simplified_msc3575/sync`, `GET /v3/joined_rooms`, `POST /v3/user/{userId}/filter`, `GET /v3/user/{userId}/filter/{filterId}` |
| Timeline reads | `GET /v3/rooms/{roomId}/messages`, `…/event/{eventId}`, `…/context/{eventId}`, `GET /v1/rooms/{roomId}/relations/{eventId}[/{relType}[/{eventType}]]`, `GET /v1/rooms/{roomId}/threads` |
| Message search | `POST /v3/search` |
| Room state reads | `GET /v3/rooms/{roomId}/state[/{eventType}[/{stateKey}]]`, `…/members`, `…/joined_members`, `GET /v1/rooms/{roomId}/hierarchy` |
| Sending | `PUT /v3/rooms/{roomId}/send/{eventType}/{txnId}` for `m.room.message` and `m.reaction`, `PUT /v3/rooms/{roomId}/redact/{eventId}/{txnId}` |
| Read position and typing | `POST /v3/rooms/{roomId}/receipt/{receiptType}/{eventId}` with `m.read`, `m.read.private` or `m.fully_read` (`m.fully_read` with a `thread_id` is refused with `400 M_INVALID_PARAM`), `POST …/read_markers`, `PUT …/typing/{userId}` |
| Conversations | `POST /v3/createRoom`, `POST /v3/rooms/{roomId}/leave`, `…/invite`, `…/kick`, `…/ban`, `…/unban`, `PUT …/state/m.room.name`, `…/state/m.room.avatar`, `…/state/m.room.power_levels` |
| Account data | `GET`/`PUT /v3/user/{userId}/account_data/{type}` for `m.direct` (computed from the conversations; a `PUT` is validated and ignored) and a fixed set of client preferences (`im.vector.setting.breadcrumbs`, `im.vector.web.settings`, `io.alkemio.chat.presence`, `io.alkemio.chat_folders`, `m.recent_emoji` and its alias `io.element.recent_emoji`, and one `org.matrix.msc3890.local_notification_settings.<device>` per device), any other type answering `404 M_NOT_FOUND`; `GET /v3/user/{userId}/rooms/{roomId}/account_data/m.fully_read`; `GET`/`PUT …/account_data/m.marked_unread`; `GET /v3/user/{userId}/rooms/{roomId}/tags` and `PUT`/`DELETE …/tags/{tag}` |
| Profiles and directory | `GET /v3/profile/{userId}`, `POST /v3/user_directory/search` |
| Presence | `GET`/`PUT /v3/presence/{userId}/status` |
| Device keys | `POST /v3/keys/upload`, `POST /v3/keys/query`, `POST /v3/keys/claim`, `POST /v3/keys/device_signing/upload`, `POST /v3/keys/signatures/upload`; `GET /v3/room_keys/version` answers `M_NOT_FOUND` |
| Media | `POST /_matrix/media/v3/upload`, `GET /v1/media/download/{server}/{id}[/{name}]`, `GET /v1/media/thumbnail/{server}/{id}`, `GET /v1/media/config` |
| Calls | `GET /v3/voip/turnServer` is always routed and answers `403 M_FORBIDDEN` unless TURN is configured. With `MATRIX_LIVEKIT_SERVICE_URL` set, discovery also advertises `org.matrix.msc4143.rtc_foci`, and these routes exist: `GET /unstable/org.matrix.msc4143/rtc/transports`, `POST /v3/user/{userId}/openid/request_token`, the call-member state and delayed-event routes, `GET /.well-known/matrix/server` and `GET /_matrix/federation/v1/openid/userinfo`. `send` accepts the call signalling event types (`m.call.*`, `org.matrix.msc4075.*`, `io.element.call.*`) when calls or TURN are configured |

Notes on behaviour that differs from a homeserver:

- `createRoom` only creates private conversations. It accepts `is_direct`, `invite`, `name`, `topic`, the matching private preset, and an initial avatar. Third-party invites, public visibility, federation and encryption are refused. `invite` is required: exactly one actor for a direct conversation, fewer than 100 for a group. `name`, `topic` and the avatar apply to groups only, and a group name, when given, is 3 to 128 characters. `onBehalfOf` creates the room for an actor the caller may act for.
- Rooms are not end-to-end encrypted. Discovery sets `io.element.e2ee.default` to `false`, so Element Web, Element Desktop and Element Classic create rooms unencrypted. An `m.room.encryption` initial state or state event is refused; Element X ignores the discovery setting and always creates direct chats encrypted, so it gets this refusal and new direct chats start on the web. Device public keys can be uploaded and queried; one-time keys are not stored, so `keys/claim` returns none, and there is no key backup.
- Element sets up cross-signing for every new device and stops at device setup until the upload succeeds. `keys/device_signing/upload` therefore answers `{}` with no user-interactive authentication step and stores nothing, and `keys/query` returns no master, self-signing or user-signing keys. `keys/signatures/upload` adds the signatures the calling device publishes for its own device keys to the stored keys, so `keys/query` returns them (Element X counts its device as verified only then). The signed object must equal the stored device keys apart from its signatures; otherwise that key is reported in `failures` and the stored keys stay unchanged. Every other entry is ignored, and the server does not verify a signature. Element Web then fails to create a key backup and shows "Unable to set up keys"; Cancel continues to the room list. Each device has its own cross-signing identity, so a user's devices show one another as unverified.
- Room state is read-only except for the conversation name, avatar and power levels listed above and, when calls are configured, a device's own call-member state. Name, topic, avatar, hierarchy edges, membership and power levels are otherwise computed from platform data.
- `send` accepts `m.text`, `m.emote`, `m.notice` and the media message types. Content keys Core does not read (`m.url_previews`, voice-note markers and formatted captions, for example) are stored as sent, in the payload's `extra`, and served back as Synapse does; a media `info` keeps unknown keys but not thumbnail fields.
- Request bodies are decoded strictly and unknown fields are rejected, except the content of `send`, whose unread keys are kept as above, and the sliding-sync and filter bodies, which ignore unknown fields. Bodies are limited to `MATRIX_MAX_REQUEST_BYTES`, and a filter body to 64 KiB.
- Push rules are the standard ones, every server default rule included, and they apply to unread counts, digests and every push. A person keeps at most 100 keyword rules, each pattern at most 255 characters: a `PUT` of a 101st rule or of a longer pattern answers 413 `M_TOO_LARGE`, while a change to an existing rule at the cap still works (the user's decision of 2026-12-30). A new keyword rule is the most important one unless `before` or `after` places it next to another of the person's keyword rules; a changed rule keeps its enabled state, and its place unless one of them moves it, and naming a rule that is not one of the person's keyword rules answers 404. A rule id starting with `.` or holding `/` or `\` answers 400, and sender rules answer 405. A keyword matches whole words only, a word being a run of Unicode letters, digits and underscores, so `foo` does not match inside `éfoo`; a keyword of wildcards alone matches an empty body too, and a wildcard matches within one line of the body, not across a line break, as in Synapse. An incoming ring, or a legacy `m.call.invite`, counts once as a missed call whatever its mentions and whatever the call rules say, unless the room is muted or an enabled master rule is silent; an enabled master rule whose actions notify counts incoming rings as it pushes them. A room's room rule ("mentions only", or "all messages" with or without the default sound) is kept with its actions as written, beside the room's mute, and one room has one room rule; its body holds only `actions`, and one naming `conditions` or a `pattern` answers 400. Actions are `notify`, `dont_notify` (or none) and the `sound` and `highlight` tweaks; any other action answers 400 and nothing is stored. A mute is the override rule whose one condition is its room and whose actions, read the same way, do not notify. Rules are judged in Matrix order: a mute silences the room before any rule, then the first enabled rule that matches decides, the room rule coming after the keyword rules and before the default underride rules. The display name, user name and `@room` rules are skipped for an event that carries `m.mentions`, and `m.mentions.room` and `@room` count only from a sender whose power level reaches the room's `notifications.room` level. A group of two joined members matches the one-to-one rules. A change to the account-level rules counts every conversation's unread events again in a continuing sync.
- A pusher registered with `/pushers/set` belongs to the calling device. It must be an `http` pusher whose `data.url` is an https URL with the path `/_matrix/push/v1/notify` and whose `data.format` is `event_id_only`. Each event its owner's rules notify of goes to the gateway in that format, at the priority the matched rule gives, with the owner's unread counts. When the owner's read receipt moves their read position in a direct or group room, the gateway is sent their counts alone, with no event, room or priority, as a homeserver does after a read; a receipt that moves nothing sends nothing, and the iOS badge of an Alkemio app does not count such a push. This is the user's decision of 2027-01-02 (D1), verbatim: "'Should reading a room clear the app-icon badge on your phone straight away' yes. Synapse and legacy did it right." The gateway's reply is read whole, up to 64 KiB, and must be one JSON object whose `rejected` is an array of strings, as the push gateway API requires. A `rejected` that names the pushkey removes the pusher, and an empty one removes none. Any other reply (longer than 64 KiB, cut short, `null`, followed by more, or with `rejected` missing, `null` or holding a non-string) leaves the outcome unknown and the pusher in place. The 64 KiB bound is the user's decision of 2027-01-02, verbatim: "(b)", answering "should Core limit how much of a push gateway's reply it reads? (b) 64 KiB, the same as Hydra". Setting a pusher without `append` ends other people's pushers of the same app id and pushkey before it registers the caller's, `append: true` keeps them, and `kind: null` deletes the caller's own: the last registration wins, as in Synapse, with no ordering or ownership machinery. This is the user's decision of 2027-01-02 (D2), verbatim: "the last one wins. anything else is complex and senseles, as server has no fucking idea WHY things has happened and WHAT was the order anyway". Signing the device out removes it. Pushers are outside the push device cap.
- Errors use the Matrix envelope (`errcode`, `error`, and `retry_after_ms` with a `Retry-After` header when the condition is temporary).

### How a request is admitted

On the routers that call the Matrix ForwardAuth endpoint, admission happens there, before any handler runs. Which router serves each Matrix path, and which of them call the Matrix ForwardAuth endpoint, is in the [gateway routing tables](architecture.md#gateway-routing). The endpoint (`/internal/forward-auth/matrix`, `cmd/core/matrix_gateway.go`) resolves the caller and returns two headers that only the gateway can set: the acting actor context and a Matrix identity (device ID, transport, authority). The Matrix routes on Core's internal listener read identity only from those headers; the file service passes the actor context on to Core's internal Matrix media routes.

A request is admitted through exactly one of three paths (`internal/adapter/matrixclient/gateway.go`):

| Path | Credential | Conditions |
|---|---|---|
| Platform session | the platform session cookie | exactly one header `X-Alkemio-Client: web`; the request on the platform's address or a registered innovation hub's own, with `Origin`, when present, exactly that address's origin |
| Bearer | `Authorization: Bearer <token>` or `access_token` query parameter | the token is introspected at the OAuth provider on every request, and the device grant it belongs to must be live |
| Anonymous peek | no session cookie and no token, with the same `X-Alkemio-Client: web` header | read-only routes only |

Rules that apply across the paths:

- A valid platform session takes precedence; a bearer token is considered only when no valid session is present.
- A session awaiting its second factor is refused with `M_UNKNOWN_TOKEN`, with or without a token. An invalid or absent session cookie does not by itself refuse a request that carries a valid bearer token. With no token, a request that sends `X-Alkemio-Client: web` is a platform-session or anonymous-peek request and is never downgraded: an invalid session there is refused with `M_UNKNOWN_TOKEN`. Any other request with no token gets `M_MISSING_TOKEN`, and an unknown token `M_UNKNOWN_TOKEN`.
- If session or token verification cannot be performed, the answer is a retryable `503`, not a denial and not an admission. The same holds when the registered hubs cannot be read for a hub origin.
- On the session path, all tabs of one platform session share one device ID, derived from the session. The server keeps nothing per tab: a web client sends `X-Alkemio-Client: web` and no instance header.
- On the bearer path, the token must belong to a declared OAuth client and to one device grant. Each (actor, device) pair holds one grant with a declared lifecycle; `POST /v3/logout` revokes it.
- On media routes an `access_token` query parameter is refused with `400 M_INVALID_PARAM`, because the query string is forwarded to the file service; send the `Authorization` header, or the session cookie from the web client. Media has no anonymous access.
- Cross-origin rules differ by path: the session path admits same-origin requests only and grants no CORS; bearer requests allow any origin without credentials.
- One rule admits the session path: a browser request is admitted only on its own address, as the edge names it (`X-Forwarded-Host`), with its `Origin`, when present, exactly that address's origin, and only when that address is the platform's or a registered innovation hub's own. A hub's own address is `https://<subdomain>.<PLATFORM_DOMAIN>` with no port, for a subdomain of a registered hub: the hub host `resolve(url)` reads (`BootService.IsHubOrigin`). Any other address is refused, with or without an `Origin`: the session cookie reaches every subdomain of the platform, and only a registered hub's address serves chat. A web page on a hub opens its chat on its own address, and the edge proxy routes the hub host's chat and session paths to the platform. Each request reads the hubs at most once: forward-auth decides, its admission reuses that verdict, and the routed request carries the identity forward-auth issued.

Anonymous peek covers room messages, a single event, event context, relations, threads and room state. The anonymous actor is evaluated by the same authorization rules as anyone else, so it reads exactly the rooms that are publicly readable. A room it cannot read answers `404 M_NOT_FOUND`, the same as a room that does not exist. There is no anonymous sync, membership, account data or write.

After admission, every handler authorizes its own read or write against current data. Being admitted proves who the caller is; it does not grant access to any room.

### Login for stock clients

Stock clients sign in against the platform's OAuth 2.0 provider. `GET /_matrix/client/v1/auth_metadata` republishes the fields Matrix clients read from the provider's metadata after verifying the issuer and the capabilities the Matrix SDK requires, adds the core service's client registration endpoint (`POST /api/oidc/register`) and, for device management, an account-management URI with the actions it supports.

Client registration (`POST /api/oidc/register`), the consent screen and the device grants are described in [Identity and sessions](identity-and-sessions.md#core-managed-clients). The account-management page that `auth_metadata` advertises is `GET`/`POST /api/oidc/matrix/devices`, where a user lists and removes their Matrix devices.

Element Classic does not speak OAuth natively, so `/_matrix/client/v3/login` offers `m.login.sso` and `m.login.token`: the SSO redirect runs an authorization-code flow with PKCE on the client's behalf through the one declared `element-classic-android` OAuth client and hands the app a login token, which the app exchanges for the bearer token. The client's `redirectUrl` is taken as given (one absolute URL; Element Classic Android `element://connect`, iOS `element://connect?transaction_id=…`, Desktop `element://vector/webapp/?element-desktop-ssoid=…`, Web its own page); the token is appended with the client's query and fragment kept. Before the sign-in starts, a consent screen ("Continue to <client>?") names the destination (its host for a web address, otherwise scheme, host and path); Cancel stops the sign-in. The token is signed by core, valid for one minute and usable once. The device ID travels in the requested scope; a requested `device_id` is answered with the assigned one. This path is mounted only when that client is declared.

The platform web client needs none of this. The GraphQL field `viewer.matrix` gives it its Matrix user ID, the base URL to use and the session expiry, and `GET /v3/account/whoami` returns its device ID.

### Live sync stream (decided, not built yet)

[Issue #22](https://github.com/alkem-io/server-go/issues/22) decides how the platform's own clients will stop polling once they have caught up. The stream is not built yet: the two stream routes below do not exist on develop, and `/versions` does not advertise the capability.

- **Transport:** server-sent events, one long-lived `text/event-stream` response from server to client. Sending, receipts, typing and presence stay ordinary requests.
- **Format:** each event is one sliding-sync response batch, `event: sync` with `id: <pos>`, in exactly the shape a POST sliding sync answers.
- **Routes:** `POST /_matrix/client/unstable/io.alkemio.sync_stream?pos=<pos>` opens the stream after an ordinary sliding-sync catch-up, with a sliding-sync request body; `PUT /_matrix/client/unstable/io.alkemio.sync_stream/{conn_id}` changes the lists and room subscriptions of an open stream without reopening it. Both are admitted like every other Matrix call.
- **Capability:** `/_matrix/client/versions`, which exists today, will list `io.alkemio.sync_stream` in `unstable_features`. A client that does not see it keeps polling; stock clients keep classic and POST sliding sync unchanged, and those stay the catch-up and fallback path.
- **Resume:** a reconnect sends `Last-Event-ID` (or `pos`). An unknown or expired position answers `400 M_UNKNOWN_POS` before the stream starts, or `event: reset` once it is open; the client then catches up afresh. The stream ends with `event: token_expired` when its access token expires and `event: signed_out` on sign-out, a revoked device or a parked actor, and sends a `: ping` comment every 20 to 25 seconds.
- **Clients reconnect forever:** on any loss of the stream they reconnect from their last `pos` with an exponential, jittered delay capped at 10 seconds, and never stop trying; while it is down they keep catching up with ordinary sliding-sync requests. Only `signed_out` stops them.
- **One sync path (user, 2027-01-02):** the wake, the position, the changed-room read and the batch building exist once. Long-poll and the stream differ only in how each connection is delivered. Both protocols already wait in one loop, and a sliding read takes its position and wait as parameters rather than from the HTTP query, so the stream adds only a delivery adapter that calls the same read in a loop. One test scenario will run over both transports and expect identical batches.
- **First server change (built):** a continuing sliding sync reads only the rooms that changed, as a continuing classic sync does ([Sync](#sync)), before the web client moves to sliding sync.

## Outside the Matrix API

A few messaging features are reached through GraphQL instead (`internal/adapter/graphql/schema/`):

| Operation | Purpose |
|---|---|
| `Room` type (`kind`, `messageCount`, `lastMessageAt`, `can { createMessage react deleteAny }`) | room summary and the caller's capabilities, for pages that show a comment count or a composer |
| `mentionCandidates` | mention autocomplete for a room |
| `resetConversation` | restarts a direct conversation between a user and a virtual contributor: the VC forgets it (its engine context goes and its running invocations are cancelled), the messages stay, and in the same transaction the VC posts the `m.notice` "Conversation restarted. I don't remember the messages above."; requires `CONTRIBUTE` |
| `sendContactMessage` | sends a `contact` message to a user or organization; it is stored in `message` with the recipient as scope and delivered as a notification, not shown in a room. A message is at most 2,048 characters, and a sender may send at most 20 in any 60 minutes (`MESSAGE_SEND_LIMIT_REACHED`). The gate is `CREATE_MESSAGE` on an organization recipient and `SEND_CONTACT_MESSAGE` on a user; `onBehalfOf` names the sending actor |
| `config.matrix`, `viewer.matrix` | server name, homeserver URL and session details for the web client |

Live updates for rooms and conversations are delivered through Matrix sync, a long-poll of at most `MATRIX_SYNC_MAX_WAIT`, not through GraphQL subscriptions. The decided stream that replaces polling for the platform's own clients is described in [Live sync stream](#live-sync-stream-decided-not-built-yet).

## Configuration

Each setting is an environment variable, or the same name in lower case under `core:` in `alkemio.yml`. Core treats Matrix as configured when any of `MATRIX_SERVER_NAME`, `MATRIX_HOMESERVER_URL`, `MATRIX_MAX_REQUEST_BYTES`, `MATRIX_SYNC_TOKEN_KEY`, `MATRIX_SYNC_MAX_WAIT`, `MATRIX_SYNC_POLL`, `MATRIX_SYNC_TYPING_HORIZON`, `MATRIX_LIVEKIT_SERVICE_URL`, `MATRIX_TURN_SHARED_SECRET` or `MATRIX_TURN_URIS` has a non-empty value (`matrixConfigurationPresent` in `internal/config/consumer.go`); `MATRIX_SYNC_DB_SLOTS` alone does not count. Without a non-empty value for one of them, Core mounts no Matrix route; the file service mounts its Matrix media routes regardless. With one, the seven from `MATRIX_SERVER_NAME` through `MATRIX_SYNC_TYPING_HORIZON` are all required and Core does not start without them.

| Setting | Purpose |
|---|---|
| `MATRIX_SERVER_NAME` | server part of every Matrix ID, a `host[:port]` |
| `MATRIX_HOMESERVER_URL` | public base URL published in `/.well-known/matrix/client` |
| `MATRIX_MAX_REQUEST_BYTES` | request body limit for Matrix routes, a positive byte count |
| `MATRIX_SYNC_TOKEN_KEY` | secret (at least 32 bytes, plain, hex or base64) that signs every server-issued token: sync, history and filter tokens, hierarchy and relation cursors, OpenID tokens and device-removal links |
| `MATRIX_SYNC_MAX_WAIT` | upper bound of a sync long-poll, a positive duration |
| `MATRIX_SYNC_POLL`, `MATRIX_SYNC_TYPING_HORIZON` | required and validated (the poll positive and shorter than `MATRIX_SYNC_MAX_WAIT`, the horizon positive), not otherwise used |
| `MATRIX_SYNC_DB_SLOTS` | requests reading the conversation snapshot (syncs, joined rooms, `m.direct`, room history) that may work at once, each holding at most one database connection: from half of `DATABASE_POOL_MAX`, rounded up, to one less than it (the default). A value outside that range stops startup |
| `MATRIX_LIVEKIT_SERVICE_URL` | HTTPS base URL (HTTP on localhost) that enables the call routes |
| `MATRIX_TURN_URIS`, `MATRIX_TURN_SHARED_SECRET` | set together, enable TURN credentials and the call signalling events |
| `PUBLIC_BASE_URL` | the platform's address for session admission and `viewer.matrix.sessionBaseUrl` |
| `PLATFORM_DOMAIN` | hub addresses are `https://<subdomain>.<PLATFORM_DOMAIN>` |
| `PRE_AUTH_COOKIE_SIGNING_KEY` | at least 32 bytes; required to mount Classic login |
| `core.matrix.mentionable_actor_kinds` (`alkemio.yml`) | actor kinds that can be mentioned; defaults to `user`, `organization`, `virtual_contributor` and `guest`, and a value that is not an actor kind stops startup |
| `core.matrix.session.device_idle` (`alkemio.yml`) | how long an idle device record lasts; 72 hours by default, whole seconds |
| `core.matrix.typing_timeout_max` (`alkemio.yml`) | the longest typing notice a client may ask for; 120 seconds by default |

The loader and its validation are in `internal/config/matrix.go`; the gateway's routes, ForwardAuth and header clearing are in the [gateway routing table](architecture.md#gateway-routing).
