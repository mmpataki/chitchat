# chitchat

**A private chat app for your home.** It looks and works like the chat apps you
already know, but it runs on your own computer, and your messages stay there.

![A family group chat with a photo, a voice message and a mention](docs/desktop.png)

One computer at home runs chitchat. Everyone else on the same Wi-Fi opens a web
address on their phone or laptop and starts chatting. There is no app to install
on their devices, no phone number to give, and no company in between. It is made
for about 10 people, such as a family, a shared flat or a small team.

<p>
  <img src="docs/phone-list.png" width="32%" alt="The list of chats on a phone">
  <img src="docs/phone-chat.png" width="32%" alt="A group chat on a phone">
  <img src="docs/phone-dark.png" width="32%" alt="The same chat in dark mode">
</p>

## What you can do

- Chat with one person or in groups
- Send photos, videos, voice messages and any kind of file
- React with emoji, mention people with `@`, and delete what you sent
- See when a message has arrived and when it has been read
- Search all your messages and file names
- Get a sound and a notification for new messages
- Pick a light or dark theme, or a compact look for people who like terminals.
  Both are behind your round icon at the top left:

![The compact look, with one line per message](docs/compact.png)

## Get started

**1. Download** the file for the computer that will run it:

| Computer | File |
|---|---|
| Windows | [chitchat-windows-amd64.exe](https://github.com/mmpataki/chitchat/releases/latest/download/chitchat-windows-amd64.exe) |
| Mac (Apple silicon) | [chitchat-mac-arm64](https://github.com/mmpataki/chitchat/releases/latest/download/chitchat-mac-arm64) |
| Linux | [chitchat-linux-amd64](https://github.com/mmpataki/chitchat/releases/latest/download/chitchat-linux-amd64) |
| Raspberry Pi (64-bit) | [chitchat-linux-arm64](https://github.com/mmpataki/chitchat/releases/latest/download/chitchat-linux-arm64) |
| Android phone, in Termux | [chitchat-android-arm64](https://github.com/mmpataki/chitchat/releases/latest/download/chitchat-android-arm64) |

So far it has been used on Linux and Android. The Windows, Mac and Raspberry Pi
files have not been tried yet, so please
[say how it went](https://github.com/mmpataki/chitchat/issues) if you use one.

**2. Run it.** On Windows, double-click the file. On a Mac or Linux, open a
terminal in the folder you downloaded it to:

    chmod +x chitchat-linux-amd64
    ./chitchat-linux-amd64

Use the name of the file you downloaded. A Mac blocks files from the internet, so
first run `xattr -d com.apple.quarantine chitchat-mac-arm64` there.

It prints a few addresses, such as `https://192.168.1.5:8443`.

**3. Open that address** on any phone or computer on the same Wi-Fi. The browser
warns you the first time, because chitchat makes its own security certificate.
Choose to continue ([why, and how to remove the warning](docs/details.md#certificate-warning)).

**4. Create an account**, then send the address to everyone else.

Keep the program running for as long as you want to chat.

## Good to know

- **It works at home.** People need to be on the same network as the computer
  that runs it.
- **Your messages are in the `chat-data` folder**, next to the program. Copy that
  folder to back them up. Messages are kept, but photos and files are deleted
  after 90 days unless you [change that](docs/details.md#options).
- **Whoever runs the computer can read everything.** Messages are encrypted on
  their way through the network, but not end to end.
- **Anyone on your network can create an account**, unless you
  [set an invite code](docs/details.md#options).
- **Notifications need the page to be open**, in a tab or in the background. A
  phone that has put the page to sleep will not be notified.

## For programmers

It is a single Go program with no dependencies, about 6 MB in size, using about
9 MB of memory with 10 people connected. You can also send and receive messages
from scripts:

    ./chat send Family "Dinner is ready"
    ./chat listen

[Technical details](docs/details.md): building, options, command line, storage,
certificates, Android and starting at boot.

## Who made this

Claude, Anthropic's AI model, wrote the code, tests and documentation in Claude
Code. mmpataki decided what to build and directed the work.

## License

MIT, see [LICENSE](LICENSE).
