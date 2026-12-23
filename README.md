# WinControl

Control Windows and Linux desktops from a browser or the command line.

WinControl is a Go service that runs on Linux. It connects to Windows over RDP and to Linux over VNC through SSH, keeps those connections open, and gives people and scripts the same live desktops.

![The WinControl viewer: a live Linux desktop fills the window, with small live pictures of two open desktops and the tools in a rail on the left](docs/images/viewer.png)

## Features

- **Browser viewer.** Mouse, keyboard, scrolling and full screen, with the desktop fitted to the window or at actual size. It works on phones too.
- **Several desktops at once.** Click a small live picture to switch. Closing a tab leaves the connection running.
- **Clear about input.** Amber appears only while your keyboard and mouse are going to the desktop. Choose **Watch** to look without touching anything.
- **Finds computers for you.** Scan your network for Windows and Linux computers and save the ones you use.
- **Commands for scripts and agents.** Click, type, press keys, take screenshots, and wait for text to appear on screen using OCR.
- **GPU video.** H.264 through VAAPI, with JPEG as a fallback. Linux desktops can also use a lossless mode.
- **Sound, file sending and resolution changes** from the viewer.
- **Virtual webcam.** Feed a desktop to video apps through v4l2loopback.
- **Automatic reconnection** after network drops and restarts.

## Screenshots

**Desktops** shows a live picture of everything that is open, and lists the rest:

![Desktops page with live pictures of two open desktops and a table of two that are not connected](docs/images/desktops.png)

| Add a desktop or scan for one | Change size, video and resolution |
| --- | --- |
| ![Add a desktop: scan results on the left, and a form for a Linux computer on the right](docs/images/add-desktop.png) | ![The Display panel open over a second desktop that shows a finished build](docs/images/display.png) |

On a phone, the controls sit below the picture:

<p>
  <img src="docs/images/phone.png" width="280" alt="The viewer on a phone, with Watch and Control, six tools and two desktops below the picture">
  <img src="docs/images/phone-desktops.png" width="280" alt="The Desktops page on a phone, with live pictures of two open desktops">
</p>

The desktops shown are demo containers.

## Quick start

You need a Linux host with Docker and Docker Compose.

> [!WARNING]
> By default only this machine and your [Tailscale](https://tailscale.com) devices can connect, and **any of them can watch the default desktop without logging in**. Read [Security](#security) before you start it.

```sh
git clone https://github.com/deonthomasgy/wincontrol-go.git
cd wincontrol-go
docker compose up -d --build
mkdir -p ~/.local/bin
install -m 755 docker/wincontrol ~/.local/bin/wincontrol
wincontrol control-link
```

Open the printed link in a browser on the same machine, choose **Desktops**, then **Add desktop**. For another computer, pass the Tailscale address you will use, such as `wincontrol control-link http://my-server:8765`. To use WinControl without Tailscale, [allow your network](#security) first.

The container runs as user and group 1000 and mounts your home directory. If your IDs differ, set the variables described in the [Docker reference](docs/reference.md#docker).

### Releases

Published versions are on the [releases page](https://github.com/deonthomasgy/wincontrol-go/releases), for amd64 and arm64:

- `wincontrol_VERSION_linux_ARCH.tar.gz` connects to Windows and Linux. It is built for Ubuntu 24.04 and later, and needs the FreeRDP 3 libraries: `sudo apt install libfreerdp-client3-3 ffmpeg tesseract-ocr openssh-client`.
- `wincontrol_VERSION_linux_ARCH_nofreerdp.tar.gz` is a static binary for Linux desktops only.
- `SHA256SUMS` holds the checksums.

To run the published container image instead of building it, use these commands in the cloned directory:

```sh
export WINCONTROL_IMAGE=ghcr.io/deonthomasgy/wincontrol-go:latest
docker compose pull
docker compose up -d --no-build
```

### Build from source

To build without Docker, install Go 1.25 or later, a C compiler, `freerdp3-dev`, FFmpeg and Tesseract, then follow the [build instructions](docs/reference.md#build).

## Command line

```sh
wincontrol connect 'Office PC'                     # open a saved desktop
wincontrol --session 'Office PC' shot office.png   # take a screenshot
wincontrol click 61 38                             # click at x, y
wincontrol type 'Hello'
wincontrol key ctrl+s
wincontrol find 'Save changes'                     # locate text on screen
wincontrol click --wait-for 'Preferences' --shot menu.png 61 38
```

Commands without `--session` use the default desktop. Run `wincontrol --help` for the full list.

## How it works

```mermaid
flowchart LR
    B[Browser] -->|HTTP and WebSocket| S[WinControl service]
    C[Command line and scripts] -->|Local API| S
    S -->|RDP| W[Windows]
    S -->|VNC over SSH| L[Linux]
    S -.->|v4l2loopback| V[Virtual webcam]
```

The RDP client is built in with FreeRDP 3. Linux desktops need an SSH login by key and a VNC server, such as x11vnc, listening on loopback.

## Security

- **Only this machine and Tailscale can connect.** To allow another network, start the service with `--allow`, such as `--allow tailscale,192.168.1.0/24`. In `compose.yaml`, that is `command: ["stream", "--allow", "tailscale,192.168.1.0/24"]`. To allow this machine only, use `--listen 127.0.0.1:8765`.
- **Viewing the default desktop needs no login.** Every device that can connect can watch it. Tailscale access rules can limit which devices reach port 8765.
- **Viewer URLs must use a known host name:** an IP address, a name without dots, or a Tailscale name ending in `.ts.net`. This stops other websites from reading the desktop through your browser. Allow another name with `--host desktop.example.com`.
- **The control link gives full input access to every desktop.** Treat it like a password.
- **WinControl does not encrypt viewer traffic itself.** Tailscale does. On any other network, use a tunnel such as SSH or a VPN. Do not expose the port to the internet.
- **Saved RDP and VNC passwords are stored unencrypted** in `~/.config/wincontrol/hosts.json`, readable only by your user.

## Documentation

The [reference guide](docs/reference.md) covers:

- [Docker setup](docs/reference.md#docker) and [building from source](docs/reference.md#build)
- [Connecting to Windows](docs/reference.md#connecting-to-windows) and [connecting to Linux](docs/reference.md#connecting-to-linux)
- [Working with multiple desktops](docs/reference.md#working-with-multiple-desktops) and the [HTTP API](docs/reference.md#session-http-api)
- [Video and the virtual webcam](docs/reference.md#live-desktop-and-virtual-webcam)
- [Screenshot descriptions](docs/reference.md#screenshot-details)

## Development

```sh
go vet .
go test ./...
```

GitHub Actions tests and builds every push to `main` and every pull request. To publish a release, push a version tag:

```sh
git tag v1.2.3
git push REMOTE v1.2.3   # the remote for the GitHub repository
```

This creates the GitHub release and the container image. A tag with a suffix, such as `v1.2.3-rc.1`, becomes a pre-release and leaves the `latest` image alone.
