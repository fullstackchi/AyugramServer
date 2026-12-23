# AyuGram sync protocol, version 1
This is the contract between `ayugram-server` ("the server") and AyuGram Desktop ("the client"). The server records deleted and edited messages of its owner's Telegram accounts, and who viewed the owner's stories. The client fetches them and shows them like locally saved ones. "Must" marks a requirement. Example answers are in `docs/protocol-fixtures/`.

## 0. Three things that are easy to get wrong

1. **The edit date alone does not identify a version.** Telegram also moves `edit_date` for hidden edits, such as a reaction. The client copies that date, so client and server can hold different dates for the same text. **So** a version carries a date range, `edit_date` to `last_edit_date`, and the client also compares the content (section 7.2).
2. **"The client is ahead" does not detect every restored backup.** After a restore, the server can pass the client's old `seq` with different events, and the client would silently miss them. **So** every event has a random `event_id`. The client sends the id of its last event, and the server checks it (section 4.2).
3. **Remembering message ids is not enough for "deleted in this app".** Clearing a chat, a topic or a date range also deletes messages that the client never loaded, so it has no ids to remember. **So** removal records can also describe a range (section 7.4).

## 1. Conventions
- **JSON** is UTF-8 without a byte order mark. Field order has no meaning.
- **Missing values:** the sender leaves the field out. The receiver treats `null` like a missing field. A missing boolean is `false`; a missing list is empty. **Unknown fields** are ignored.
- **64-bit ids** (users, chats, media, albums, custom emoji) are decimal strings. Message, topic and story ids are numbers.
- **Times** are Unix seconds in UTC, as whole numbers. **Durations** are seconds and may have a fraction.
- **Text offsets and lengths** count UTF-16 code units, as Telegram does. An emoji outside the basic plane counts as 2. If a string contains half of a surrogate pair, the server replaces it with U+FFFD, which keeps all offsets.
- **Hashes** are SHA-256 in lowercase hexadecimal, 64 characters. **Base64** for images is the standard alphabet with padding. **Base64url** in the link has no padding.
- **Compatibility:** within `/v1`, fields and types may be added, but never removed or changed. Anything else needs `/v2`.

## 2. Connection link
```
ayusrv1://<host>:<port>/<pin>/<token>
ayusrv1://192.0.2.10:8443/AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8/ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8
```

| Part | Rule |
|---|---|
| `ayusrv1` | Fixed, lowercase. The digit is the version of the link format. |
| `host` | IPv4 address, IPv6 address in square brackets (`[2001:db8::10]`, no zone), or DNS name |
| `port` | 1 to 65535, always present |
| `pin` | SHA-256 of the server certificate in DER form, base64url, exactly 43 characters |
| `token` | 32 random bytes, base64url, exactly 43 characters |

- The client first removes all spaces and line breaks, because a terminal may wrap the link.
- It rejects everything else that does not match: user names, queries, fragments, padding, and base64url whose unused bits are not zero.
- The link is a password. Neither side writes it, the token or the `Authorization` header to a log. The client stores it encrypted.

## 3. Transport
### TLS and access
- TLS 1.2 or newer. The server creates a self-signed ECDSA P-256 certificate on first start and keeps it. A new certificate needs new links. The server does not offer session resumption, so every handshake carries the certificate.
- The client compares the pin on **every** connection after the handshake and **before it writes the first byte**. It ignores the certificate's name, dates and issuer, and never uses the system's trusted certificates as a substitute.
- Every request carries `Authorization: Bearer <token>`, with the token spelled as in the link. The server stores only the SHA-256 of a token.
- A token belongs to one device, opens every account on the server, and can be revoked alone. Within 5 seconds after a revocation the server closes that device's connections, and new requests get 401.

### HTTP
- HTTP/1.1. The client sends only `GET` requests without a body. There are no redirects, cookies or compression.
- **Every answer to a well-formed request has a `Content-Length` and is never chunked.** This keeps the client's HTTP code small. The answer to a request that is not valid HTTP may lack it, and the connection is then closed.
- Connections may be reused. The server keeps an idle one for at least 90 seconds. If a reused connection closes before any answer byte, the client repeats the request once on a new connection, without a delay.
- The client uses one connection per account loop and at most two for files. The server must allow 32 open requests per device.
- Before the first valid token from an address, the server accepts only 8 connections at a time from it (for IPv6: from its /64 network) and closes further ones at once. It also closes a connection that has sent no valid token within 10 seconds. A known address is remembered for 30 days, also over a restart of the server. The normal retry delay is enough for the client.
- Client time limits: 10 seconds to connect, 10 for the handshake, `wait` + 15 for the start of an answer, and 30 without any new byte.
- **Retry delay:** 1, 2, 4, 8, 16, 32 and then always 60 seconds, each changed randomly by up to 20%. A successful answer resets it. When the system reports that the network is back, the client tries at once.

## 4. Endpoints
### 4.1 `GET /v1/server`
No parameters. Example: `server-info.json`.

| Field | Type | Meaning |
|---|---|---|
| `protocol` | number | `1` |
| `server_version`, `server_time` | string, time | For display only |
| `device.name` | string | The name the owner gave to this token |
| `accounts` | list | All accounts on this server. May be empty. |
| `accounts[].user_id`, `.name` | id, string | Telegram user id and display name |
| `accounts[].state` | string | `ok`; `connecting`: Telegram is not reachable now; `login_required`: the session ended and the owner must log in on the server; `frozen`: Telegram has frozen the account, recording goes on as far as Telegram allows. An unknown value counts as `ok`. |
| `accounts[].log_id`, `.last_seq` | string, number | 32 hexadecimal characters that name the log; its newest published `seq`, 0 if empty |

The client calls it after connecting, when the settings page opens, when an account logs in or out in the app, and every 15 minutes. It then runs one event loop for each account that is logged in **both** here and in the app. In the state `login_required` the log is still served, and the settings page shows a warning.

### 4.2 `GET /v1/accounts/{user_id}/events`
| Parameter | Rule |
|---|---|
| `log_id` | Required. The log that `after` belongs to. |
| `after` | Required. The last processed `seq`, or 0 to start from the beginning. |
| `after_id` | The `event_id` of that event. Required when `after` is greater than 0. |
| `limit` | 1 to 200, default 100. The largest number of events. |
| `wait` | 0 to 60, default 0. Seconds to wait if there is no newer event. The client uses 50. |

Answer (example: any `events-*.json`):

| Field | Type | Meaning |
|---|---|---|
| `log_id` | string | The log of these events |
| `last_seq` | number | The newest published `seq` when the answer was made |
| `events` | list | Events with `seq` greater than `after`, in ascending order |

- Newer events are answered at once. Otherwise the server waits until one is published or `wait` is over, and then answers 200 with an empty list.
- An answer is at most 8 MiB. The server may return fewer events than `limit`, but at least one if a newer one exists. A single event is at most 1 MiB.
- The client asks again immediately after each answer.
- The server answers `position_invalid` if `log_id` is not the current one, `after` is greater than its newest `seq`, or its event number `after` does not have the id `after_id`.

### 4.3 `GET /v1/files/{sha256}`
- The answer is the raw content with `Content-Type: application/octet-stream` and `Accept-Ranges: bytes`. The real type is in the event.
- The client may send `Range: bytes=N-`. The server answers 206 with `Content-Range`. Other range forms may be answered with the whole file and status 200.
- If the client asked for a range and gets 200, it starts the file from the beginning.

### 4.4 Errors
An error has a JSON body: `{"error": {"code": "...", "message": "..."}}`. The client decides by `code` and, if it does not know the code, by status. `message` is English text for logs.

| Status, `code` | Cause | What the client does |
|---|---|---|
| Wrong pin (no HTTP) | Another certificate | Sends nothing. Shows a warning with no "continue anyway". Tries again every 60 seconds, because a hotel network can cause this for a while. |
| No connection, timeout, broken answer, invalid JSON | Network or server fault | Retry delay. The position does not change. |
| 400 `bad_request` | Wrong parameter | A program error. Log it and use the retry delay of 60 seconds. |
| 401 `unauthorized` | Token missing, unknown or revoked | Stops all requests and asks for a new link. Tries again only after a new link or an app restart. |
| 404 `unknown_account` | Account removed from the server | Ends this loop and calls `/v1/server`. Keeps all local data. |
| 404 `unknown_file` | The server lost the file | Marks the file as unavailable. Asks again only when the user clicks it. |
| 404 `not_found` | Unknown path | Shows "the server is too old or too new". Retry delay of 60 seconds. |
| 409 `position_invalid` | Section 4.2. The body also has `log_id`. | Stores that `log_id` with position 0 and starts again. On a second 409 in a row it uses the retry delay. |
| 416 `bad_range` | Range starts at or after the end | Deletes the partial file and starts again, once. |
| 429 `too_many_requests`, 500 `internal`, 503 `unavailable` | Too many requests; server fault; starting or stopping | Waits for `Retry-After` seconds if present, otherwise the retry delay |

## 5. Events
| Field | Type | Meaning |
|---|---|---|
| `seq` | number | Position in the log. Starts at 1 and grows. Gaps are allowed. |
| `event_id` | string | 32 random hexadecimal characters |
| `type` | string | `deleted`, `edited` or `story_viewers` |
| `deleted_at` | time | `deleted` only: when the server learned of the deletion. For a message with an auto-delete timer, when the timer ran out. |
| `replaced_at` | time | `edited` only: the Telegram edit date of the edit that replaced this version. If Telegram gave none, as for self-destructing media (5.4), the time when the server learned of the change. |
| `message` | object | `deleted`: the last content. `edited`: the **old** version. Missing in `story_viewers`. |
| `story_id`, `viewers` | number, list | `story_viewers` only, section 5.5 |

A client that meets an unknown `type` skips the event and moves its position past it.

### 5.1 Peer
Used wherever a field is a *peer*. The type is separate, because a small group and a channel can have the same number.

| Field | Type | Meaning |
|---|---|---|
| `type` | string | `user`, `group` (small group) or `channel` (channel or supergroup) |
| `id` | id | Positive number without any `-100` prefix |
| `name` | string | Display name when the message was stored. Missing if unknown. |
| `username` | string | Without `@`. Missing if there is none. |
| `bot` | boolean | True if the user is a bot. Missing otherwise, also if unknown. |

### 5.2 Message
| Field | Type | Meaning, and when it is missing |
|---|---|---|
| `chat` | peer | Always. The chat with the message; in a private chat, the other person. |
| `id` | number | Always. Telegram message id. |
| `date` | time | Always. When it was sent. |
| `from` | peer | Always. The shown sender. The server fills it in where Telegram leaves it out: the other person, the account itself, or the channel. |
| `out`, `post` | boolean | Sent by this account; a channel post |
| `silent`, `invert_media` | boolean | Sent without sound; text is shown above the media |
| `edit_date` | time | Always. When **this content** appeared. 0 for the original version. |
| `last_edit_date` | time | Always. The newest Telegram edit date seen while this content was current, hidden edits included. Equal to `edit_date` if there were none. |
| `post_author` | string | Signature of a post. Missing if there is none. |
| `via_bot` | peer | Only if sent through an inline bot |
| `views` | number | Only for messages with a view counter. The value when the server last received the message; it may be old. |
| `media_group_id` | id | Same value for all parts of an album. Missing outside albums. |
| `topic` | object | Only in a forum: `id` (number, 1 for "General") and `title` (missing if unknown) |
| `forward` | object | Only for forwarded messages, section 5.3 |
| `reply` | object | Only for replies, section 5.3 |
| `text` | string | Missing if empty. Caption if there is media. |
| `entities` | list | Section 6.1 |
| `media` | object | Section 6.2. Missing if there is none. |
| `rich` | boolean | The message is a Telegram "rich message" (headings, tables, several files). `text` and `entities` are a plain version made by the server, cut after 100,000 UTF-16 units. The client's own plain version may differ, see 7.2. |
| `attachments` | list | Only with `rich`: the files inside the message, in order, each a media object of section 6.2 with a `file`. A client may ignore this field in version 1. |

If the server first sees a message that already has an edit date, `edit_date` is that date. If Telegram marks that edit as hidden (`edit_hide`), `edit_date` is 0 and `last_edit_date` is Telegram's date.

Not carried in version 1: service messages (the server publishes no event for them), reactions, buttons, fact-checks and payment details.

### 5.3 Forward and reply
| `forward` field | Type | Meaning |
|---|---|---|
| `date` | time | Always. Date of the original message. |
| `from` | peer | Original sender or channel. Missing if the sender hides the account. |
| `name` | string | Name of a hidden sender. Used when `from` is missing. |
| `message_id` | number | Id of the original channel post, if known |
| `post_author` | string | Signature of the original post, if any |
| `saved_from` | object | `chat` (peer) and `message_id`: where a message in Saved Messages came from |

| `reply` field | Type | Meaning |
|---|---|---|
| `message_id` | number | The message replied to. Missing for a story or a hidden original. |
| `chat` | peer | Only if that message is in another chat |
| `top_id` | number | First message of the thread, if any |
| `story_id` | number | Only for a reply to a story; `chat` is its owner |
| `from` | peer | Sender of the message replied to, if known |
| `text` | string | First 200 UTF-16 units of that message or less, if known. Used when the client does not have it. |
| `quote` | object | Only if a part was quoted: `text`, `entities` (offsets inside the quote) and `offset` (position in the original text) |

### 5.4 Self-destructing media
View-once and timed media disappears when it is opened on any device, while the message itself stays. Telegram sends no edit for this.

1. The server publishes an `edited` event with the old version, `ttl_seconds` and the file included. `replaced_at` is the time of opening.
2. The new current version has the same text. Its `media` keeps `type` and `ttl_seconds`, has **no** `id`, and its `file` is `unavailable` with the reason `expired`.
3. If the message is deleted later, the `deleted` event carries that new version. The file is only in the `edited` event.

The client should offer the edit history for such a message although Telegram does not mark it as edited. Example: `events-self-destruct.json`.

### 5.5 Viewers of the owner's stories
Telegram shows who viewed a story only until some time after its end, normally 24 hours. After that only accounts with Premium see the list. The server reads the list while Telegram gives it, and the client goes on showing it. This covers only stories on the profile of the account itself. *The programs in `bin/` do not send this event yet.*

A `story_viewers` event has `story_id` (number, the story of this account) and `viewers`, a list with 1 to 500 entries:

| `viewers[]` field | Type | Meaning |
|---|---|---|
| `user` | peer | Always. Its type is `user`. |
| `date` | time | Always. When this person viewed the story, as Telegram gives it. |
| `reaction` | object | The person's reaction to the story. Missing if there is none. |

A `reaction` has a `type`: `emoji` with the field `emoji` (string), or `custom_emoji` with the field `emoji_id` (id). The client shows a viewer with an unknown reaction type without a reaction.

- **An event is not the whole list.** It contains only people who are new, or whose `date` or `reaction` changed, since the last event of this story. The order of the entries has no meaning. The client merges the events, see 7.5.
- Each entry is complete: a missing `reaction` means that the person has none now.
- The server never reports that somebody is no longer in Telegram's list. Whoever was seen once stays.
- People who only forwarded or reposted the story are not included.

Example: `events-story-viewers.json`.

## 6. Content types
### 6.1 Entities
Each has `type`, `offset` and `length`. Entities may overlap.

| Types | Extra fields |
|---|---|
| `bold`, `italic`, `underline`, `strikethrough`, `spoiler`, `code` | none |
| `mention`, `hashtag`, `cashtag`, `bot_command`, `url`, `email`, `phone`, `bank_card`, `ton_address` | none |
| `pre` | `language`, missing if not given |
| `blockquote` | `collapsed` (boolean) |
| `text_link` | `url` |
| `text_mention` | `user_id` |
| `custom_emoji` | `emoji_id`. The text holds the ordinary emoji. |
| `formatted_date` | `date` (time) and `format`, a list of `relative`, `short_time`, `long_time`, `short_date`, `long_date`, `day_of_week` |

The server leaves out Telegram entity types that are not in this list. The client ignores an entity that has an unknown type, reaches outside the text, or lacks a required field. The text itself is always shown.

### 6.2 Media
Common fields:

| Field | Type | Meaning |
|---|---|---|
| `type` | string | From the table below |
| `id` | id | Telegram's photo or document id. Missing for types without a file and for media that destroyed itself (5.4). |
| `file` | object | Section 6.3. Present for all types with a file. |
| `preview` | object | Small still image: `mime_type` (`image/jpeg`, `image/png` or `image/webp`), `width`, `height` and `data` (base64). At most 32 KiB decoded and 320 pixels per side. Missing if the server has none. |
| `spoiler` | boolean | Hidden until clicked |
| `ttl_seconds` | number | Only for self-destructing media. For display; the client does not start a timer. |

| `type` | Fields. Those in brackets may be missing. |
|---|---|
| `photo` | `width`, `height`. The file is the largest size. |
| `video` | `width`, `height`, `duration` |
| `animation` | `width`, `height`, (`duration`). GIF or silent video. |
| `video_note` | `width`, `height`, `duration`. Round video. |
| `voice` | `duration`, (`waveform`: list of up to 100 numbers from 0 to 31) |
| `audio` | `duration`, (`title`), (`performer`) |
| `document` | none; the name is in `file.name` |
| `sticker` | `width`, `height`, (`emoji`), (`set_name`). The format follows from `mime_type`: `image/webp`, `application/x-tgsticker` or `video/webm`. |
| `web_page` | `url`, (`site_name`), (`title`), (`description`). The client may show only the text. |
| `location` | `latitude`, `longitude`, (`live`: boolean), (`title`), (`address`) |
| `contact` | `phone`, `first_name`, (`last_name`), (`user_id`) |
| `poll` | `question`, `options` (list of strings), (`closed`), (`multiple`), (`quiz`) |
| `dice` | `emoji`, `value` |
| `story` | `chat` (peer), `story_id` |
| `unsupported` | `name`: short lowercase name of the Telegram type, such as `giveaway` |

**A type that the client does not know or cannot draw:** it shows the text, the `preview` if there is one, and a line with the type name. If there is a `file`, it is offered as a document.

### 6.3 File
| Field | Type | Meaning |
|---|---|---|
| `status` | string | `available` or `unavailable`. An unknown value counts as `unavailable`. |
| `sha256` | hash | Always if available, otherwise missing |
| `size` | number | Bytes. Always if available, otherwise if known. |
| `mime_type` | string | Always. `application/octet-stream` if unknown. |
| `name` | string | Original file name, if any. The client must clean it before using it as a path. |
| `reason` | string | If unavailable: `expired` (Telegram no longer has it), `too_large` (over the server's limit), `not_kept` (the message was not deleted for a long time, and the server had already removed its copy to save space) or `failed`. An unknown value counts as `failed`. |

An unavailable file is shown with its preview and a note, never with an endless loading sign. The client does not ask Telegram for it.

## 7. Deduplication, on the client
The client applies each event in **one database transaction** that contains the lookup, the change, the file request and the new position (`log_id`, `seq`, `event_id`). Local saves use the same lock and the same functions. A local save and a server event for the same message therefore run one after the other, and the second one finds the first. The result must be the same in either order.

"Message key" below means (account, chat type, chat id, message id).

### 7.1 Deleted messages
At most one row exists per message key. A unique index enforces this.

1. If a removal record covers the message (7.4), skip the event.
2. If there is no row, insert one.
3. If there is a row, keep it and fill only its empty fields, media and file included. Replace the text, entities and media together only if the event has a greater `edit_date`, or if the date of the row is unknown.
4. If the message is in memory and not yet marked, mark it. Never create a second message object, a notification or an unread count.

### 7.2 Edit versions
Convert the event to the stored form first, then compare. Two versions of one message key are **the same** if both conditions hold:

- the text is equal, or the event has `rich` and the local copy is a rich message too; and the media ids are equal or one of them is unknown;
- the date ranges `edit_date` to `last_edit_date` overlap, or one of the dates is unknown.

If the same version exists, keep it and fill only its empty fields. Otherwise insert the event. A removal record skips the event, as in 7.1.

So two different texts from the same second are both kept, and a text that returns later (A, B, A) is kept twice, because the dates differ.

**Rules for local saves.** The date of an original version is 0. It is never the current time. If the message has a hidden edit, the date is stored as unknown. Rows saved before this protocol existed also get an unknown date.

### 7.3 Files
Before any transfer, in this order:

1. The file with this SHA-256 is already stored: link to it.
2. A transfer of this SHA-256 is running or waiting: join it.
3. A complete copy with the same Telegram media `id` is on this computer: use it if its SHA-256 matches. For a photo, a copy that is at least as wide and high is also accepted, because Telegram keeps several sizes.
4. Otherwise request it from the server.

A transfer writes to a temporary file and continues it with `Range` after an interruption. The client then checks the size and SHA-256 and renames the file. If the check fails, it deletes the file and tries once more from the beginning, and after that marks it as failed until the next start. Waiting transfers survive a restart. They never hold up events.

### 7.4 Removal records
The client writes a record **before** it sends the deletion to Telegram, and never expires it.

| The user | Record |
|---|---|
| deletes messages here, or removes marked ones | Each message key |
| clears or deletes a chat, or a topic | Chat (and topic), all ids up to the newest known id |
| deletes a range of dates | Chat, first and last date |
| deletes everything from one member | Chat, sender, all ids up to the newest known id |
| removes one old version in the edit history | Message key, `edit_date`, `last_edit_date` and text |

A record covers both `deleted` and `edited` events. The last kind covers only that version, compared as in 7.2. Deletions made on other devices create no record, so those messages are shown.

### 7.5 Viewers of stories
At most one row exists per (account, story id, user id). A unique index enforces this.

1. If there is no row, insert one with `date`, `reaction` and the names.
2. If there is a row, ignore an entry with a smaller `date`. Otherwise replace `date` and `reaction`, also by "none", and keep the old name if the entry has none. So at an equal `date` the entry with the greater `seq` wins, for example when a reaction was added later.
3. An entry without `user.id` or `date` is skipped. The other entries of the event are applied.

For the display the client joins the rows with the list from Telegram, one line per person. If both name a person, Telegram's date and reaction win. The number of views comes from Telegram and may be larger than the number of known people. Removal records do not concern viewers.

## 8. Guarantees
### The server
1. **Order.** When an event becomes visible, every event with a smaller `seq` is already visible.
2. **Final.** A published event never changes and never disappears. `event_id` stays the same.
3. **Files settled.** An event is published when each of its files is stored or known to be unavailable. The server decides within 6 hours of connected time and then publishes with `failed`. A file that the server had already removed (`not_kept`) is downloaded again if the message still exists in Telegram with the same media. A slow file delays only events of its own message.
4. **Files stay.** The content of every published `available` file is kept for good, and its hash and size are correct.
5. **Per message:** `edited` events come in the order of the versions, and `deleted` comes last and at most once. Between different messages, the order of `seq` is the order of publishing, not of deletion. Clearing a whole chat gives one event per message.
6. **Real edits only.** A version is published only if the text, entities or media ids changed. Hidden edits, reactions, views and buttons only move `last_edit_date`.
7. **No guessing.** If the server never had the content, it publishes nothing. It also cannot know versions that came and went while it was offline, and Telegram does not report every deletion in large channels and supergroups. The same holds for viewers: whoever viewed a story after the last time the server read its list is missing, and so is every viewer of a story whose list opened and closed while the server was off.
8. **Everything is sent.** The account's own messages (`out`) and bot chats are included. Filtering is up to the client. Telegram does not say who deleted a message, so the server cannot say it either. One exception: when the owner clears the history of a channel or supergroup only for themselves, the server publishes nothing.
9. **New log, new `log_id`:** when an account's data was removed from the server and the account is added again, or when its log is lost. A new login after a lost session or a logout that kept the data continues the same log. A restored backup keeps its `log_id`; `after_id` protects the client.

### The client
1. It saves the position only together with the applied event, and moves it only forward or to 0.
2. **A full replay changes nothing:** no new row, no file transfer, nothing removed comes back.
3. It skips an event that lacks a required field, logs its `seq`, and continues. One bad event must not block the log.
4. It applies its own settings: it ignores `edited` events with `out`, and events that "save deleted messages", "save edit history" or "save for bots" excludes, as AyuGram does for local saves. No setting excludes `story_viewers`. When the user turns such a setting on, or an update teaches the client a new type, it starts again from 0. A client that has skipped `story_viewers` therefore gets all of these events after its update, because the server keeps them like all others.
5. It never uses an event as a reason to contact Telegram.
6. It treats names, texts and files from the server as untrusted input.

## 9. Test cases
"S" and "C" say which side automates the test. Fixture names are in `docs/protocol-fixtures/`.

| No. | Side | Test | Expected |
|---|---|---|---|
| 1 | S C | Every entry in `links.json`; the server also parses a link it created | Valid links give the listed parts, invalid ones are rejected |
| 2 | C | Another certificate: from the start, from a trusted issuer, or only on the second connection | That server receives no byte of HTTP |
| 3 | S C | Missing, wrong and revoked token | 401; the client stops all loops |
| 4 | S | Revoke one of two tokens during a long poll | Only that device is disconnected |
| 5 | S | Every answer type | `Content-Length` is present, never chunked |
| 6 | S | Long poll with no event, then with one published after 2 seconds | Empty list after `wait`; answer at once |
| 7 | S | `limit`, 8 MiB limit, invalid parameters | Correct pages without a gap; 400 |
| 8 | S | Two events finish their transactions in the opposite order | No reader ever skips one |
| 9 | S C | `log_id` changed; `after` too large; `after_id` wrong | 409; the client restarts from 0 |
| 10 | S C | Restore a backup, then publish past the client's position | 409; the client gets the new events |
| 11 | C | All fixtures, applied in the order of `seq` | Every message has the expected fields |
| 12 | C | All fixtures twice, and once from 0 after the end | The database is identical, no transfer |
| 13 | C | Stop the client after each step of applying an event | No loss and no duplicate after a restart |
| 14 | C | `events-unknown-types.json` | Text is kept, the file is offered, the unknown event is skipped |
| 15 | C | Event without `message.id`, followed by a good event | The first is skipped, the second applied |
| 16 | C | Local save and server event for one message, in both orders and at the same time | One row, same content, file included |
| 17 | C | Local row without a file, then the event with a file | The row gets the file |
| 18 | C | `events-edit-versions.json`; local version with a date inside the range | Two versions, no duplicate |
| 19 | C | Versions A, B, A; two different texts in one second | Three rows; two rows |
| 20 | C | Old row with an unknown date, same text | No duplicate |
| 21 | S | Reaction, then a real edit | One version with `edit_date` 0 and a later `last_edit_date` |
| 22 | S | A file that never arrives, and the deletion of another message | Published as `failed` after the limit; the other event is not delayed |
| 23 | C | Each kind of removal record, then a replay from 0; deletion on another device | Nothing comes back; the message is shown |
| 24 | C | File present by hash; present by media id; running transfer | No request; no request; one request |
| 25 | S C | Break a transfer in the middle | It continues with `Range`; the hash is correct |
| 26 | C | Wrong content with the correct size | Rejected, one more try, then failed |
| 27 | C | `events-video-unavailable.json` | Preview and note, no request |
| 28 | C | File names `../../x`, `C:\x`, `con` and one with 300 characters | Nothing is written outside the media folder |
| 29 | S C | Offsets in `events-text-entities.json` | Each entity covers the intended words |
| 30 | C | A small group and a channel with the same number and message id | Two separate rows |
| 31 | C | Network lost during a long poll | Retry delays grow; reconnects at once on the network signal |
| 32 | S | Search the logs after all tests | No token, link or message text |
| 33 | C | Turn on "save for bots" after skipped events | The skipped messages appear |
| 34 | S | Read the same list again; then a new viewer, a new reaction, a removed reaction | No event; one event with only the new or changed people |
| 35 | S | Somebody disappears from the list; the list closes; a story of somebody else or of a channel | No event |
| 36 | C | `events-story-viewers.json`, once, twice and from 0 | Three people for story 7, Bob with the custom emoji; one for story 8; nothing changes later |
| 37 | C | An entry with a smaller `date`; one without `user.id` between two good ones; one with an unknown reaction type | Ignored; the good ones are applied; shown without a reaction |
| 38 | C | Telegram's list and the stored rows name partly the same people | One line per person |

**Fixtures.** The `events-*.json` files with events are pages of one log for the account `1000000099`. Sorted by `seq`, they form the complete log 1 to 22. `events-empty.json` is the answer after its end. `files/` holds the content of every available file, named by its hash, so that a test server can serve it. The voice file and the "future" file hold invented bytes and cannot be played. All names, ids and the token in the link are invented.

## Why some rules are as they are
| Rule | Reason |
|---|---|
| 3: no TLS session resumption | A resumed handshake carries no certificate, and the client must check the pin on every connection |
| 3: `Content-Length` only for well-formed requests | Go's HTTP library answers broken requests itself, before our code runs. The client never sends such requests. |
| 3: up to 5 seconds until a revocation closes connections | The `revoke` command is a separate process. The service finds the change in the database. |
| 4.1: the state `frozen` | A frozen account still connects, so without this the owner would not notice. A client that does not know it treats it as `ok`. |
| 5: `replaced_at` may be the server's time | Telegram gives no edit date when media destroys itself |
| 5: `deleted_at` for a timer | The server knows exactly when the timer ran out, and may notice it later |
| 5.1: the field `bot` | The client needs it for "save for bots" when it does not know the user |
| 5.2: `views` may be old | Fetching current counters for every message would cost many requests |
| 5.2, 7.2: the fields `rich` and `attachments` | Layer 237 has messages whose text is only in a separate `rich_message` field. Without a rule their whole content would be lost. AyuGram makes its own plain text from it, so texts cannot be compared. |
| 5.4: self-destructing media | The message stays when the media goes, so this is an old version and not a deletion. |
| 5.5: only new and changed viewers | A published event never changes, and repeating a list of thousands of people at every reading would fill the log |
| 6.3: reason `not_kept` | The server removes files of undeleted messages after some time, normally 30 days. None of the other reasons is true for that case. |
| 8.3: a removed file is fetched again | Possible after an edit of the caption, because the message still exists. Impossible after a deletion. |
| 8.7, 8.8: some deletions are missing, and nobody is named | Telegram does not send everything for large channels, and never says who deleted a message |
| 8.8: clearing a channel only for oneself | Telegram sends one number instead of ids, and nothing was deleted for others. In private chats and small groups Telegram reports this like any other deletion, so it is published there. |
| 8.9: a new login keeps the log | Otherwise every lost session would make the client replay everything |

The fixtures `seq` 18 and 19 are examples for 5.4 and for a rich message. For a rich message the server cuts the text so that an event stays below 1 MiB.
