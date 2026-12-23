# ayugram-server

ayugram-server is a small program for your own server. It connects to your Telegram account and remembers messages and files. When somebody deletes or edits a message, the old content is still there. Your AyuGram Desktop fetches it from this server as soon as your computer is on, even if the computer was off when it happened.

It only reads. It never sends a message, never marks anything as read, and never shows you as online.

**Please read [Risks](#risks) before the first login.** O'zbekcha qo'llanma: [docs/QOLLANMA.md](docs/QOLLANMA.md).

It also remembers who viewed your own stories, see [Viewers of your stories](#viewers-of-your-stories).

**You also need an AyuGram Desktop with the page "Server" in its settings. It is not published yet.** The usual AyuGram has no such page and cannot use this server. If you want to write a client yourself, [docs/PROTOCOL.md](docs/PROTOCOL.md) describes everything.

So far the program has run only against a fake Telegram. Nobody has logged in to the real one with it yet.

## What you need

- A computer that is always on: a small rented server, a home server, or a Raspberry Pi with a 64-bit system. Linux and Windows work. One processor core and 1 GB of memory are enough, see [Memory and traffic](#memory-and-traffic).
- About 25 GB of free disk space with the normal settings to begin with, and more over the years, see [Disk space](#disk-space). Less is possible, see [Settings](#settings).
- One open TCP port, normally 8443. AyuGram must be able to reach it.
- An API id and an API hash of your own. Open <https://my.telegram.org>, log in, choose "API development tools" and create an application. Any name will do. Treat the API hash like a password.

## Installation

The finished programs for Linux are in `bin/`. Each one is a single file without other requirements, so nothing is compiled on your server. Everything except Dokploy starts with this folder. On the server:

```sh
sudo apt install git
git clone --depth 1 https://github.com/fullstackchi/AyugramServer.git
cd AyugramServer
```

The commands for systemd and Docker were tried exactly as they are here, on a new Debian 13 with one processor core and 1 GB of memory: installation, restart, a crash, a restart of the computer, backup and update. The login was tried only up to the first question, and recording was tried with a fake Telegram. The program for ARM has not run on a real ARM computer yet.

If you do not want to trust the finished programs, see [Are these programs from this source?](#are-these-programs-from-this-source)

### Linux with systemd

Use the file for your computer: `linux-amd64` for Intel and AMD, `linux-arm64` for ARM. `uname -m` shows `x86_64` or `aarch64` (ARM).

```sh
sudo install -m 755 bin/ayugram-server-linux-amd64 /usr/local/bin/ayugram-server
sudo useradd --system --home-dir /var/lib/ayugram-server --shell /usr/sbin/nologin ayugram
sudo install -m 644 packaging/ayugram-server.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now ayugram-server
sudo -u ayugram /usr/local/bin/ayugram-server login
```

The service starts first and waits. The last command asks for your account. Run all other commands in the same way, as the user `ayugram`, for example `sudo -u ayugram /usr/local/bin/ayugram-server status`. The log is in `journalctl -u ayugram-server`.

### Docker

If you do not have Docker yet: `sudo apt install docker.io` on Debian and Ubuntu. Put `sudo` in front of the commands if you are not root.

```sh
docker build -t ayugram-server .
docker run -d --name ayugram --restart unless-stopped -p 8443:8443 -v ayugram-data:/data ayugram-server
docker exec -it ayugram ayugram-server login
```

If you publish another port, for example with `-p 9000:8443`, name it in the address that `login` or `link` asks for: `203.0.113.5:9000`.

Run all other commands in the same way: `docker exec ayugram ayugram-server status`. The log is in `docker logs ayugram`. The image contains only the program, and no shell.

### Dokploy

Nobody has tried this with Dokploy itself yet. It follows from the documentation and the source code of Dokploy 0.31. The settings for the volume, the port and the update were tried with Docker Swarm, which Dokploy uses. Dokploy itself [needs at least 2 GB of memory and 30 GB of disk space](https://docs.dokploy.com/docs/core/installation). On a smaller server, use Docker or systemd without Dokploy.

1. Create an application. Under "Provider", choose "Git" and enter the "Repository URL" `https://github.com/fullstackchi/AyugramServer.git` and the "Branch" `main`. Save.
2. Under "Build Type", choose "Dockerfile" and enter `Dockerfile` as the "Docker File". Save.
3. Under "Advanced", add a "Volume Mount" with the volume name `ayugram-data` and the mount path `/data`. A "Bind Mount" does not work without more steps, because the program does not run as root. **Without the volume, every new deployment loses the login and all messages.**
4. Under "Advanced", "Ports", publish port 8443 to the target port 8443, TCP, with the mode "Host". The mode "Ingress" hides the addresses of the callers, and then the protection against too many unknown connections counts everybody as one. Do not add a domain: AyuGram must reach the program directly.
5. Leave the number of replicas at 1. In the swarm settings, set the "Order" of "Update Config" to `stop-first`. Otherwise Dokploy starts the new container while the old one still uses the data. The new one then refuses to run, and the update fails.
6. Deploy. Then log in on the server itself, with SSH. The terminal of Dokploy does not work here, because the image contains no shell. `docker ps` shows the name of the container: `docker exec -it <name> ayugram-server login`

### Windows, or just trying it out

There is no finished program for Windows here. Install [Go](https://go.dev/dl/) 1.27 or newer, download this repository ("Code", "Download ZIP" on its page), open a terminal in its folder, and build it. This takes some minutes and about 6 GB of memory:

```powershell
go build -o ayugram-server.exe ./cmd/ayugram-server
```

Then start the program in the same folder without any command:

```powershell
.\ayugram-server.exe
```

The first time, it asks everything and then keeps running. The next time, it asks nothing. It runs until you press Ctrl+C or close the window. While the PC is off or asleep, nothing is saved.

For the other commands, open a second terminal in the same folder, and leave the first one open: `.\ayugram-server.exe status`. PowerShell needs the `.\` in front. The data is in `%LocalAppData%\ayugram-server`.

Windows may ask whether the program may use the network. AyuGram on the same PC works without it. For AyuGram on another computer, allow it.

A program started like this stays off when it ends by itself, for example after a connection that hangs for good. For a PC at home that records all the time, let something start it again: a service that restarts it on failure, or the Windows Task Scheduler. There, make a task that runs `ayugram-server run` at startup, and let the trigger repeat the task every 5 minutes without an end. Choose "Do not start a new instance" for a task that is already running, and switch off "Stop the task if it runs longer than". Do not rely on "If the task fails, restart": it may not notice that a program ended with an error. Do the first login in a terminal, as the same user and with the same data folder.

## First login

The program asks these questions:

1. **API id and API hash.** The hash stays invisible while you type or paste it.
2. **Phone number**, with the country code.
3. **Code.** Telegram sends it to your other Telegram apps, or by SMS. Type it only here. Do not send it to anybody and do not write it into a Telegram chat, not even to yourself: Telegram then makes it invalid.
4. **Two-step verification password**, if you have one. It also stays invisible, and it is not stored.
5. **Address of this server**, as the computer with AyuGram reaches it. For a rented server this is its public IP address. If AyuGram runs on the same computer as the server, enter `127.0.0.1`. At home, the suggested address (often `192.168...`) works only in your own network, and the router can change it later.

You can press Ctrl+C at every question. Before the login is complete, nothing of it is saved. After four wrong codes or passwords the program stops, because Telegram blocks a number after too many wrong tries. Wait a while before you try again. If you stop at the last question, the login is already complete: only the link is missing. `ayugram-server link` creates it. On Windows, the next start asks for the address again.

Afterwards, Telegram shows a new device with the name "ayugram-server" under Settings, Devices. **Do not end this session there**, or the server stops saving messages until you log in again.

The server saves messages from this moment on, also while the last question is still open. It does not load older messages.

**To add another account,** run `ayugram-server login` again while the service is running. It offers the API id of the first login: press Enter to use it again. The links that you already have work for the new account too. Log in to this account in AyuGram as well, to see its messages.

## Connecting AyuGram

At the end of the first login you see a link that begins with `ayusrv1://`. Select it with the mouse and copy it with the right mouse button. In a terminal, Ctrl+C can stop the program instead. If the link goes over two lines, copy both.

In AyuGram Desktop, open Settings, "AyuGram Preferences", "Server". Paste the link into "Connection link" and press "Connect". After a moment, "State" shows "Connected". This needs an AyuGram Desktop that has this page, see the beginning.

- The link is a password. Whoever has it can read everything that the server has saved.
- It is shown only once and is meant for one AyuGram. For a second computer, create a second link: `ayugram-server link`. If you lost a link, create a new one and revoke the old one.
- If a computer is lost, run `ayugram-server devices` and `ayugram-server revoke <device id>`.
- If AyuGram cannot connect, open the port in the firewall, for example with `sudo ufw allow 8443/tcp`. Many providers have one more firewall on their website.

The connection is encrypted. The link contains the fingerprint of the server's certificate, so you need no domain and no certificate from anybody else.

## Commands

| Command | What it does |
|---|---|
| `login` | Connects an account. Run it again to add another account, or after a login was lost. |
| `logout <account id>` | Ends the login. The saved messages stay. |
| `link` | Creates a link for one more AyuGram. Without questions: `link -address 203.0.113.5 -name Laptop` |
| `devices` | Lists all AyuGrams that have a link. |
| `revoke <device id>` | Makes the link of one device invalid. |
| `status` | Shows the accounts, the last sign of life of each connection, the saved data and problems. |
| `run` | Runs the service without any question. |

All commands work while the service is running. It notices changes within a few seconds.

## Settings

Settings are options of `run`, or environment variables. For systemd, write them into the unit with `sudo systemctl edit ayugram-server`. For Docker, use `-e`.

| Option | Variable | Normal value | Meaning |
|---|---|---|---|
| `-data` | `AYUGRAM_DATA` | depends on the system | Folder with all data. Set it for all commands, not only for `run`. |
| `-listen` | `AYUGRAM_LISTEN` | `:8443` | Address and port for AyuGram |
| `-max-file` | `AYUGRAM_MAX_FILE` | `2GB` | Larger files are not saved |
| `-max-channel-file` | `AYUGRAM_MAX_CHANNEL_FILE` | `50MB` | The same for broadcast channels |
| `-keep-days` | `AYUGRAM_KEEP_DAYS` | `30` | How long a file is kept if nothing happens to its message |
| `-max-storage` | `AYUGRAM_MAX_STORAGE` | `20GB` | Space for all these files together |
| `-large-file` | `AYUGRAM_LARGE_FILE` | `50MB` | Files above this size are dropped first when the space is used up |
| `-min-free` | `AYUGRAM_MIN_FREE` | `2GB` | Downloads stop when the disk has less free space |

If you change the port, existing links stop working. Create new ones.

### Memory and traffic

| State | Linux, one slow core, 1 GB | Windows |
|---|---|---|
| Just started, without an account | 6 MB | |
| Just started, with an account | 26 MB | 26 MB |
| After 20,000 messages and 20,000 deletions | up to 93 MB | 44 MB |
| Peak while 20,000 messages arrive at once | 138 MB | 100 MB |

These numbers were measured with a fake Telegram. The Linux was an emulated computer, many times slower than a rented server: there, the 20,000 messages took about 50 seconds. The whole system, Debian and the server together, used about 310 MB, and 360 MB with Docker. Building the image took 20 seconds and at most 370 MB. The processor has almost nothing to do between messages: about one second per minute even there.

The traffic depends on your chats, and nobody has measured it with a real account. The server downloads every new file in your chats once, up to the size limits, because it cannot know which message will be deleted. So expect about as much incoming traffic as all these files together. AyuGram fetches only deleted and edited messages with their files. If your provider limits the traffic, lower `-max-file` and `-max-channel-file`.

### Disk space

Three things need space. `ayugram-server status` shows how much of it each one uses.

- **The text of all messages.** It is kept for good, also of messages that nobody deletes, because the server cannot know what will be deleted one day. A short message needs about 330 bytes. With what belongs to files, edits and deletions, it is up to 450 bytes on average.

  | Messages a day | In one year | In ten years |
  |---|---|---|
  | 1,000 | 0.12 to 0.16 GB | 1.2 to 1.6 GB |
  | 50,000, with large and busy groups | 6 to 8 GB | 60 to 82 GB |
  | 83,000 | 10 to 14 GB | 100 to 136 GB |

- **Files of deleted and edited messages.** They are kept for good too, and do not count for `-max-storage`.
- **All other files.** They stay within `-keep-days` and `-max-storage`.

Downloads stop when less than `-min-free` is left. The log warns earlier, below twice that space, and `status` below 4 GB. When the disk is completely full, nothing more can be saved, so look at `status` from time to time.

### Viewers of your stories

Telegram shows who viewed your story only until 24 hours after its end. Later, only accounts with Premium see the list. The server reads the list in time and keeps it: who, when, and with which reaction. AyuGram fetches it from there.

- Only stories on your own profile count, not those of channels or of other people.
- The server reads the list one hour after you post the story, then every 8 hours, and the last time half an hour before Telegram closes it. For a normal story with up to 100 viewers these are 7 requests, and for one with 1,000 viewers about 26. In addition, the server asks about once a day which stories you have.
- Whoever was seen once stays saved, also if Telegram does not show this person any more.
- If the server was off for more than 6 hours, it looks at your 20 newest stories in the archive. It still gets the viewers of all whose list is open. Lists that Telegram has already closed are lost.
- Somebody who views a story in the last half hour before the list closes can be missing. If you post more than about 60 stories at the same time, the last reading does not reach all of them, and people who came after the reading before it can be missing.

There is nothing to set.

## Backup

The data folder contains everything, also the login to your Telegram account. Keep a backup as safe as a password, best encrypted.

1. Stop the service: `sudo systemctl stop ayugram-server`
2. Copy the whole folder, so that only root can read the copy: `sudo sh -c 'umask 077; tar -C /var/lib -czf ayugram-backup.tar.gz ayugram-server'`
3. Start the service: `sudo systemctl start ayugram-server`

To restore it, stop the service, move the present folder away with `sudo mv /var/lib/ayugram-server /var/lib/ayugram-server.old`, run `sudo tar -C /var/lib -xzf ayugram-backup.tar.gz`, and start the service.

With Docker:

```sh
docker stop ayugram
(umask 077; docker cp ayugram:/data - > ayugram-backup.tar)
docker start ayugram
```

The `-` makes a tar file that remembers who owns the data. With a plain copy, the restored server could not open it. To restore it into an empty volume, for example on another computer, build the image there and then:

```sh
docker create --name ayugram --restart unless-stopped -p 8443:8443 -v ayugram-data:/data ayugram-server
docker cp - ayugram:/ < ayugram-backup.tar
docker start ayugram
```

On Windows, stop the program and copy the folder `%LocalAppData%\ayugram-server`.

**Never run a copy of the folder next to the original.** Telegram destroys a login that is used in two places at the same time. To move to another computer, stop the old service for good, copy the folder, and only then start the new one.

An old backup is still useful after a lost login: start with it, and run `login` again.

## Update

**Make a [backup](#backup) first.** The new version converts the data at its first start. After that, an older version cannot open it any more and says so. The backup is the only way back.

Then stop the service, get the new version with `git pull`, replace the program, and start the service again. No new login is needed, and the links stay valid.

With Docker, build the new image, then run `docker rm -f ayugram` and the same `docker run` as before. The data stays in the volume `ayugram-data`. With Dokploy, press "Deploy" again.

## If something is wrong

Start with `ayugram-server status`.

- **NOT RUNNING:** nothing is being saved. Look at the log.
- **LOGIN REQUIRED:** Telegram ended the login. The reason is shown. Saved messages are safe. Run `login`.
- **FROZEN:** Telegram has frozen your account. The message shows until when, and where you can appeal. The server keeps recording what Telegram still allows.
- **"Last sign of life" is more than half an hour ago:** the connection may hang, or there is no internet connection. The server opens a new connection when Telegram does not complete one within 3 minutes. It notices a connection that hangs later after about an hour, writes the details to the log, and connects again. If that is impossible, the program ends, and systemd or Docker starts it again. A program that you started by hand stays off; see "Windows, or just trying it out".
- **"belongs to the user ...":** run the command as this user, as the message shows.

## Risks

**Your Telegram account.** This is the most important risk.

- Telegram's [rules for programs](https://core.telegram.org/api/terms) forbid some things that this server does. Point 1.4 names two of them: keeping content that should disappear, and a "ghost mode".
- Telegram [watches accounts](https://core.telegram.org/api/obtaining_api_id) that log in with unofficial programs. Such an account can be limited, frozen or banned. This would affect your whole Telegram account, not only this server.
- Nobody can tell you how likely this is. Bans directly after a login have been reported mostly for new accounts.
- The server is careful. It uses your own API id, says honestly what it is, and sends no messages. It asks about channels one after another with a pause in between, a longer one in the first hour after a login. About a quiet channel it normally asks only every six hours. After the connection was broken, it asks once what is new, at most once a minute. If connections keep breaking, or Telegram answers with errors, its pauses grow. It asks a few times a day who viewed your stories, and only if you have posted one. When Telegram demands a waiting time, it waits, also after a restart. This makes the risk smaller, but not zero.
- Telegram sells a lasting history of the viewers of your stories as a part of Premium. The server only keeps what Telegram shows your account anyway, but nobody can say how Telegram sees that.
- If your account is banned by mistake, write to recover@telegram.org.

**Your server.** The data folder contains your messages and a login to your Telegram account. They are not encrypted, because the program must start without asking you. Whoever controls the server, including the provider, can read them and use your account. Choose a provider that you trust, encrypt the disk if you can, and keep the system up to date.

**Other people.** The server keeps what others wanted to delete. Depending on where you live, laws on privacy can apply to that. Handle it with care.

## What cannot be saved

- **Secret chats.** They exist only on the devices that started them.
- **Everything before the first login**, and messages that were sent and deleted while the server was off.
- **Some deletions in large channels and groups.** Telegram does not tell every member about all of them. Private chats and small groups do not have this limit.
- **Files that disappear before their download is complete**, for example a large video that is deleted after a few seconds. The text is still saved.
- **Files above the size limits**, and files whose message is deleted after the server has already dropped the file.
- **Who deleted a message.** Telegram does not say it. Messages that you delete yourself are saved too.
- **Calls, reactions to messages, and stories.** Of your own stories, the server saves only the viewers.

## Are these programs from this source?

Yes, and you can check it. The same source and the same version of Go give the same files, byte for byte. You need [Go](https://go.dev/dl/), Git and about 6 GB of memory. On Windows, use the terminal "Git Bash".

```sh
git clone https://github.com/fullstackchi/AyugramServer.git
cd AyugramServer
GOTOOLCHAIN=go1.27.0 sh tools/build.sh
git status --short bin
```

The third command replaces the programs in `bin/` with newly built ones. The last one prints nothing if they are the same.

## Checking your Linux server

This runs all tests on your own server, and then the program itself, without contacting Telegram. Nothing is compiled there, so 1 GB of memory is enough. On a computer with Go and about 6 GB of memory:

```sh
sh tools/build-linux-check.sh
scp bin/linux-check-amd64.tar.gz root@203.0.113.5:
```

On the server (`arm64` instead of `amd64` for ARM):

```sh
tar -xzf linux-check-amd64.tar.gz
sudo linux-check/linux-check.sh
```

The last line must be `ALL CHECKS PASSED`. To check the Docker image too, build it first and name it: `sudo linux-check/linux-check.sh ayugram-server`. A server that is already running is left alone. The check also plays through whole days, which takes a few minutes on a fast computer and more than an hour on a very slow one. Some tests have time limits, so a very slow or busy computer can fail one of them. Then repeat the check when the computer has nothing else to do.

## For developers

`go test ./...` runs all tests against a small fake Telegram, some of them with the whole program in a real terminal. Nothing ever contacts the real Telegram. `sh tools/race-check.sh` runs them on Linux with the race detector. It compiles everything, so it needs Docker and more memory than a small server has. On Windows, the race detector needs a C compiler, for example the portable one from [WinLibs](https://winlibs.com/). In PowerShell, with its `bin` folder in place of `...`: `$env:PATH = "...;$env:PATH"; $env:CGO_ENABLED = 1; go test -race -timeout 20m ./...`

To test a client without Telegram, see [docs/devserver.md](docs/devserver.md).

The programs in `bin/` contain software of others. [THIRD-PARTY-LICENSES.txt](THIRD-PARTY-LICENSES.txt) has the licences.
