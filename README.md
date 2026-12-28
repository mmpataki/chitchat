# chitchat

Self-hosted chat for about 10 people on a local network: DMs, groups, voice
messages, files, Markdown and emoji. It is one binary with no dependencies and
uses under 10 MB of memory.

    make          # needs Go 1.24+
    ./chat        # prints the addresses to open

Copy the `chat` file anywhere to install it. Everything it stores is in
`chat-data/`; back up that directory. `make -j2 dist` builds for other systems.

The camera button opens the phone's own camera app, or a webcam view on a computer.

The magnifier finds messages and file names, in all chats or in the open one,
including archived messages. Every word you type must appear.

Type `@` to mention someone in the chat. They see the message highlighted, an `@`
next to the chat's unread count, and "mentioned you" in the notification.

Click a person's name anywhere, in a mention, above a message or in a group's
member list, to open your chat with them.

Your round icon has the settings. **Compact monospace mode** shows chats like a
terminal, one line per message, with people's icons if you want them. It is set
separately on each device.

Hover over a message, or press and hold on a phone, to react, copy or delete it.
You can delete your own messages; that removes the text and file from the server.

Ticks on your messages: clock = sending, one = on the server, two = received,
two blue = read. In a group, everyone has to have received or read it.

## Options

    -addr :8443              listen address
    -data chat-data          data directory
    -invite CODE             require a code to create an account
    -max-upload 200          largest file, in MB
    -keep-files 90           delete attachments after this many days, 0 = never
    -cert FILE -key FILE     use your own certificate
    -http                    plain HTTP, for use behind an HTTPS proxy
    -reset-password NAME     set a new random password (stop the server first)

Without `-invite`, anyone who can reach the server can sign up.

## Command line

The same binary can send and receive, for scripts:

    ./chat login -new bot              # create an account for your scripts, once
    ./chat send home "Dinner is ready"
    df -h | ./chat send home           # standard input
    ./chat send mpataki -file report.pdf "This week"
    ./chat listen                      # 18:02 [home] Asha: hello
    ./chat listen -json -chat home     # one JSON object per line

`send` exits with 0 once the message is saved on the server. Put `--` before
text that may start with a dash: `./chat send home -- "$text"`.

`listen` prints messages that arrive after it starts, reconnects by itself and
then prints what it missed. Use one long-running `listen` rather than calling
`listen -n 1` in a loop, which misses messages between calls:

    ./chat listen -json | while read -r m; do ... done

It leaves out messages from its own account, so that a script cannot answer
itself; `-mine` includes them. That is why scripts are better off with their own
account. Add it to the groups it should see.

`login` uses the server on this computer unless you add `-server
https://192.168.1.5:8443`. It asks for the password, or takes it from
`$CHITCHAT_PASSWORD`. It saves a login token, not the password, in `~/.chitchat`;
anyone who can read that file can use the account. Set `$CHITCHAT_LOGIN` to
another file to use several accounts.

## Storage

    chats/<id>.log       newest messages, one JSON object per line
    archive/<id>/*.gz    older messages, compressed
    reacts/<id>/         reactions
    files/<id>/          uploads
    state.json           accounts, groups, read markers

Messages are synced to disk before anyone sees them. When a chat's log reaches
256 KB, the older half moves to the archive. This is automatic and nothing is
deleted: scrolling back, reacting and deleting work the same on old messages.
To read an archive directly: `zcat chat-data/archive/<id>/*.gz`.

Uploads are not compressed. They are deleted 90 days after they were sent, judged
by the file's modification time; the message stays. Change that with
`-keep-files`, or use `-keep-files 0` to keep everything.

`make test` runs the storage tests, `make bench` the benchmarks.

## Certificate warning

Browsers allow the microphone and notifications only over HTTPS, so the server
makes its own certificate and browsers warn about it on the first visit. Accept
the warning, or install the certificate from `https://<address>/ca.crt` (also
linked under your avatar) to remove it. It is only valid for private addresses
and local names. Android needs it installed for notifications.

Notifications arrive while Chat is open in a tab or in the background. Phones
suspend background pages, so a closed or long-idle phone will not be notified.
New messages also beep, once you have clicked or typed in the page. Turn that off
per device under your round icon.

## Android (Termux)

Use the `android-arm64` build; the Linux one cannot see the phone's addresses.
Run `termux-wake-lock` first and set Termux's battery use to Unrestricted, or
Android may stop the server in the background.

## Run at boot (Linux)

`~/.config/systemd/user/chat.service`:

    [Unit]
    Description=chitchat
    StartLimitIntervalSec=0
    [Service]
    ExecStart=%h/chat -data %h/chat-data
    Restart=always
    RestartSec=5
    [Install]
    WantedBy=default.target

Then `systemctl --user enable --now chat && loginctl enable-linger`.

## Who made this

Claude, Anthropic's AI model, wrote the code, tests and documentation in Claude
Code. mmpataki decided what to build and directed the work.

## License

MIT, see [LICENSE](LICENSE).
