# devserver: the whole chain without the real Telegram

```
fake Telegram → the real server program → the link → the real AyuGram
```

The stand runs the real program `ayugram-server` with its normal settings, in a process of its own. Only Telegram is a fake (package `faketg`), which is not part of the real program. One account is already logged in. Nothing contacts the real Telegram.

## Start

```
go run ./cmd/devserver -telegram -user 1000000099
```

It is ready when it has printed two lines:

```
ayusrv1://...                         the link for AyuGram, a normal one
commands: http://127.0.0.1:8444       where the calls below go
```

| Flag | Default | Meaning |
|---|---|---|
| `-user` | `1000000099` | user id of the account; it must be the one of the session in the app |
| `-listen` | `127.0.0.1:8443` | address for AyuGram |
| `-control` | `127.0.0.1:8444` | address for the calls; only a loopback address is accepted |
| `-data` | a temporary folder | data folder of the program; it must be empty or new |

Port 0 means any free port. The log of the program goes to the standard error output. Ctrl+C ends everything. Without `-telegram` it only serves the fixtures of the protocol, [PROTOCOL.md](PROTOCOL.md).

## Chats

They have the ids of the fixtures.

| `chat` | Id | Name |
|---|---|---|
| `private` | user 1000000001 | Alice Example |
| `group` | small group 3000000001 | Small Group |
| `supergroup` | channel 2000000001 | Example Group |
| `channel` | broadcast channel 2000000002 | Example News |

All messages come from Alice, and in the channel from the channel. They carry the present time.

## Calls

All are `POST`. An answer other than 200 has the reason as text. A call that changes messages returns when the fake Telegram has sent the update, not when the server has stored it: wait for the event.

| Call | Parameters | What it does |
|---|---|---|
| `/send` | `chat`, and if wanted `text`, `media`, `size`, `timer`, `id`, `count` | a new message; the answer has its id, and for a file `size` and `sha256` |
| `/edit` | `chat`, `id`, `text`, `count` | changes the text |
| `/delete` | `chat`, `id`, `count` | deletes the message for everybody |
| `/open` | `chat=private`, `id` | the owner has opened a view-once photo on another device |
| `/viewers` | `story`, `viewers` | publishes who viewed the story with this id; see below |
| `/break` | | ends all connections between the program and Telegram, and refuses new ones |
| `/restore` | | allows them again, and waits until the program is back |
| `/restart` | | kills the program, as a power failure would, and starts it with the same data folder; the link stays valid |
| `/cut` | `bytes` | ends the connection to AyuGram that receives the last of so many bytes, once; see below |

- `media` is `photo` (a real JPEG, 800 × 600), `once` (the same as a view-once photo), `voice` or `document`.
- `size` is for `voice` and `document`, in bytes. Default 102400, at most 1073741824. The content is random, so a voice message cannot be played. The fake keeps all files in memory.
- `timer` is the auto-delete time of the message in seconds. The fake does not delete the message by itself: use `/delete`.
- `id` is chosen by the stand, from 10001 upwards, if it is missing. `private` and `group` share their numbers, as in Telegram.
- `count`, up to 10000, sends, edits or deletes so many messages with consecutive ids. The fake packs up to 100 of them into one update, as Telegram does. With `media` they all share one file.
- `/cut` counts all bytes to AyuGram from now on, also those of other answers and of the encryption. Choose a number that is clearly larger than a page of events and smaller than the file.

- `/viewers` does not go through the fake Telegram: it puts one `story_viewers` event into the log. `viewers` is a JSON list with 1 to 500 entries as in section 5.5 of the protocol. They are published exactly as given, so a test can also send a person twice, an older date or a broken entry. The call ends all connections of AyuGram once, so that it asks for news at once.

## Examples

```
U=http://127.0.0.1:8444

curl -X POST "$U/send?chat=private&text=hello"
{"chat":"private","id":10001,"count":1}
curl -X POST "$U/edit?chat=private&id=10001&text=changed"
curl -X POST "$U/delete?chat=private&id=10001"

curl -X POST "$U/send?chat=group&media=photo&text=look"
curl -X POST "$U/send?chat=private&media=once"
curl -X POST "$U/send?chat=private&text=soon+gone&timer=86400"

# two people viewed the story 7
curl "$U/viewers" -d story=7 --data-urlencode 'viewers=[
  {"user": {"type": "user", "id": "1000000001", "name": "Alice Example"}, "date": 1790010060, "reaction": {"type": "emoji", "emoji": "❤"}},
  {"user": {"type": "user", "id": "1000000002", "name": "Bob Sample"}, "date": 1790010000}]'

# a large file breaks off in the middle
curl -X POST "$U/send?chat=private&media=document&size=50000000"
curl -X POST "$U/delete?chat=private&id=10005"
curl -X POST "$U/cut?bytes=20000000"

# 5,000 deletions at once
curl -X POST "$U/send?chat=supergroup&id=20000&count=5000"
curl -X POST "$U/delete?chat=supergroup&id=20000&count=5000"
```

In PowerShell: `Invoke-RestMethod -Method Post "http://127.0.0.1:8444/send?chat=private&text=hello"`. With a list: `Invoke-RestMethod -Method Post "http://127.0.0.1:8444/viewers" -Body @{story = 7; viewers = $json}`.

## Good to know

- A message that is deleted while the program is off or cut off, and that the program has never seen, is lost. Telegram no longer has it. So send first, wait until the server has it, then `/break` or `/restart`, and then delete.
- The server publishes an event for a deleted message with a file only when it has the file.

## What the stand does not show

- Real Telegram has limits, delays and rare answers that the fake does not have.
- After `/restore` the fake announces a new session, and the program then asks for what it missed. Real Telegram may instead continue the old session and repeat the missed updates by itself. The fake cannot do that.
- The messages do not exist in the app: the app has a made-up session and no connection to this fake. A test of the app has to create them there itself, with the same ids.

The automated test is `TestStand` in `cmd/devserver/telegram_test.go`. It uses every call.
