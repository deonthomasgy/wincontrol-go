# WinControl reference

The full guide to installing, configuring and using WinControl. For an overview, see the [README](../README.md).

A Go CLI and browser viewer for controlling Windows and Linux desktops from Linux. The stream service connects to Windows with FreeRDP or to Linux with VNC over SSH. Both use the same viewer, input commands, screenshots, OCR, and virtual webcam.

It can instead drive the FreeRDP window of a Docker bridge container, as earlier versions did. That bridge needs FreeRDP visible on its X display, `xdotool`, ImageMagick `import`, Tesseract, and GNU `timeout`.

## Build

From the repository root, with Go 1.25 or later, a C compiler, and the FreeRDP 3 development files:

```sh
sudo apt install freerdp3-dev        # Debian and Ubuntu
go build -o "$HOME/.local/bin/wincontrol" .
wincontrol status
```

The binary then needs the FreeRDP 3 libraries (`libfreerdp3-3`, `libfreerdp-client3-3`, `libwinpr3-3`) wherever it runs. `go build -tags nofreerdp`, or a build with cgo disabled, makes a wincontrol without them that supports VNC over SSH and the RDP bridge container. The stream service also needs host FFmpeg to send video from its own connection.

Text recognition (`find`, `wait`, `--wait-for`) uses the host's Tesseract (`sudo apt install tesseract-ocr`), or the bridge container's when the host has none. WebP screenshots use the host's ImageMagick.

## Docker

`compose.yaml` runs the stream service in a container built from the `Dockerfile` (Ubuntu with FreeRDP 3, FFmpeg with VAAPI and Vulkan, Tesseract and ImageMagick), so the host needs only Docker:

```sh
docker compose up -d --build
install -m 755 docker/wincontrol ~/.local/bin/wincontrol
```

`docker/wincontrol` is the `wincontrol` command for the host and for agents such as Pi: it runs each command inside the container with `docker exec`, from the same working directory, so `wincontrol shot data/x.png` writes `./data/x.png` as before. It needs membership of the `docker` group. Set `WINCONTROL_CONTAINER` to use a container with another name.

The container:

- runs as your user (`WINCONTROL_UID`/`WINCONTROL_GID`, default 1000) with the `video` and `render` groups (`WINCONTROL_VIDEO_GID`/`WINCONTROL_RENDER_GID`, default 44 and 115) for the webcam and the GPU;
- sees your home directory and `/tmp` at the same paths, so it reads `~/.config/wincontrol/rdp.conf`, keeps trusted certificates in `~/.config/wincontrol/freerdp`, and runs Mirage from `~/.local/bin/cactus` for `--details`. Screenshot paths and the working directory must be under one of those two; the wrapper refuses other screenshot paths, which would otherwise stay inside the container;
- uses the host network, so the viewer is on port 8765 as before and Windows is reached as from the host;
- keeps the control credential in `~/.local/state/wincontrol`, so the base control link survives restarts. To revoke every control link, delete `~/.local/state/wincontrol/wincontrol/*.token`, run `docker restart wincontrol`, and get a new link with `wincontrol control-link`;
- mounts `/dev` and may use only video4linux and DRI devices, so a loopback camera created later is picked up;
- restarts with Docker, at boot included. Give the password with `password-file` in the settings: the container does not see your shell's environment.

The container supports direct RDP and VNC over SSH. `mode = bridge`, `--container` and `--display` need the docker CLI and do not work there.

Stopping the wrapper (Ctrl-C, or an agent's command timeout) stops the command in the container. An agent should still pass a `--timeout` shorter than its own limit, because a killed wrapper cannot pass anything on.

`docker logs -f wincontrol` shows the service log. After changing the code, run `docker compose up -d --build`.

## Commands

Run from the directory where you want relative screenshot paths to resolve. For example, from another project:

```sh
cd ~/projects/my-app
wincontrol click --settle 2s --shot data/editmenu.png 61 38
```

When a dialog or menu contains recognizable text, wait for that text instead of choosing a fixed delay:

```sh
wincontrol --timeout 20s click --wait-for '^Preferences' --shot data/editmenu.png 61 38
wincontrol find 'Company' 'File'
wincontrol wait --shot data/dialog.png 'Save changes'
```

```sh
wincontrol move 61 38
wincontrol dbl 85 138
wincontrol key Escape
wincontrol key ctrl+F4
wincontrol type 'Hello'
wincontrol shot /tmp/windows.png
wincontrol reconnect
```

Coordinates are relative to the desktop's top-left corner. `find` prints matching word or line centers, confidence, and text. Patterns are case-insensitive Go regular expressions. `wait` and `--wait-for` poll fresh frames and optionally save the first matching frame. Use a pattern specific to the new screen or dialog if the same text is already visible before an action. Screenshot output can go to stdout with `--shot -` or `shot -`.

The command deadline defaults to 30 seconds and covers input, capture, and OCR; a command waits within it for a connection that is starting or coming back. Screenshots are written atomically. Input is sent once, and waiting for text only repeats capture and OCR.

The commands reach the connection through the stream service at `http://127.0.0.1:8765`, authenticated with the same local credential as `control-link`. Set `--viewer URL` before the command for a service on another port. Set `--container` or `--display` before the command to drive a bridge container's FreeRDP window instead.

Use `wincontrol --help` for the command reference.

## Working with multiple desktops

One direct stream service can keep several RDP or VNC desktops connected. Open a private control link, choose **Desktops**, then **Connect** for another profile. **Open** returns to an existing session. The small live pictures beside the desktop switch only this tab. They refresh every few seconds. Open a link in a new tab to keep both pictures visible. Closing a tab leaves its connection running.

Each profile has one connection shared by everyone viewing it. **Disconnect** on the **Desktops** page closes that connection for all viewers and agents using it. Other desktops stay connected. Disconnect before editing or deleting a profile. Two profiles for the same Windows login can still compete for the same Windows session.

Agents can select a desktop for each command. Quote names with spaces and put `--session` before the command.

```sh
wincontrol hosts
wincontrol connect 'Test console'
wincontrol sessions --json
wincontrol --session 'Test console' status
wincontrol --session 'Office PC' shot office.png
wincontrol --session 'Test console' control-link
wincontrol disconnect 'Test console'
```

- `hosts` and `sessions` accept `--json`. Use a saved **host ID** with `connect`. Running it twice reuses the same connection.
- `--session` and `disconnect` take a live **session ID** or an exact, unique name. A command resolves its target once, including input, OCR waits, and the final screenshot. Use the session ID for a sequence of commands that should stop if someone closes and reopens the desktop.
- Reconnects and network retries keep the session ID. Disconnecting or restarting the service invalidates the ID and its viewer URL. Open a fresh link from **Desktops**. Stale commands fail without sending input to another desktop.
- The **Default** desktop serves the base viewer URL, the webcam and commands without `--session`. Disconnecting it leaves those routes offline until that profile is opened again. **Open this one at startup** chooses the default for the next service start. Only that profile opens automatically. The original `rdp.conf` desktop is available with `wincontrol connect config` when there is no saved profile named `config`.
- Every device that can connect to the service can view the default desktop without the control link. The control link grants access to **all** desktops, even if its initial URL points at only one session. The legacy bridge supports one desktop.

### Session HTTP API

Send the existing control credential in `X-WinControl-Control` for all the following requests. Browser requests must be same-origin. Keep the credential private and out of the URL query string.

| Request | Result |
| --- | --- |
| `GET /api/hosts` | Saved host IDs and names, password-presence flags and the startup profile in `active`. |
| `POST /api/hosts/{hostID}/connect` | Starts connecting (201) or returns the existing session (200). Both return a session object. |
| `POST /api/hosts/{hostID}/startup` | Saves the next startup choice (204). Use `config` for `rdp.conf`. |
| `GET /api/sessions` | Open sessions with `id`, `profile`, `name`, `default`, protocol and desktop state. Check `connected` or `waiting` after an asynchronous connect. |
| `DELETE /api/sessions/{sessionID}` | Closes just this session (204). An already closed ID returns 410. |

Use `/s/{sessionID}/` for the viewer. Prefix desktop routes with `/s/{sessionID}`, including `/api/state`, `/api/screenshot?format=png` (add `&width=240` for a smaller picture), `/api/input`, `/api/upload`, `/rdp/resolution`, `/rdp/reconnect`, `/status`, video and audio. Scoped media also requires the header. The input WebSocket authenticates in its first message. During disconnect cleanup an immediate reopen can return 409. Wait for cleanup before retrying.

## Live desktop and virtual webcam

Run `wincontrol stream` to serve the desktop at `http://HOST:8765/` and attach a Linux virtual webcam when it becomes available. The default listener is `0.0.0.0:8765`, which accepts connections from this machine and Tailscale only. Any of those devices can view the default desktop. [Who can connect](#who-can-connect) explains how to change that. The viewer supports full screen. Video applications can also read the Motion JPEG feed at `/stream.mjpeg` or the H.264 feed at `/desktop.mp4?video=full`. Plain `/desktop.mp4` is timed for the browser viewer: it places each frame it sends one frame interval after the last, however much time passed, so it does not suit recording or timed playback.

```sh
wincontrol stream --listen 0.0.0.0:8765 --fps 60 --video diff
```

On this Linux host, create the camera for the current boot with the installed v4l2loopback driver:

```sh
sudo modprobe v4l2loopback video_nr=10 card_label='WinControl RDP' exclusive_caps=1
```

The running streamer detects the device by its card label and starts feeding it automatically. Select **WinControl RDP** in a webcam picker or open `/dev/video10` in a V4L2 application. With exclusive capabilities enabled the camera advertises capture support after the producer attaches. The user running the streamer needs write access to the device. [v4l2loopback device options](https://github.com/v4l2loopback/v4l2loopback#options)

If a newly created loopback camera advertises 30 FPS to webcam applications, run `v4l2-ctl -d /dev/video10 --set-parm 60` after the streamer attaches. Use the same rate as the stream.

Use `--device /dev/videoN` to select an existing loopback device, or `--device off` for the viewer alone. Use `--listen 127.0.0.1:8765` for a local-only viewer. The stream runs until interrupted. Browser capture starts when a viewer connects and stops after the last one disconnects. The webcam feed runs while its device exists and, on a host-network bridge, the FreeRDP window is present.

The default target is 60 FPS. Set `--fps` to any integer from 1 to 60 to adjust it. The FPS counter reports frames sent to that viewer in the last second.

### Who can connect

The service checks every request before it answers, video and input included:

- **Network.** Connections from the machine running WinControl are always accepted. `--allow` lists the others: `tailscale` (the default), `all`, or addresses and ranges such as `192.168.1.0/24`, separated by commas. The list replaces the default, so include `tailscale` to keep it: `--allow tailscale,192.168.1.0/24`. `--allow ''` accepts this machine only.
- **Host name.** The viewer URL must use an IP address, `localhost`, a name without dots, or a name ending in `.ts.net`. Otherwise a website could point its own name at WinControl and read the desktop through your browser. List any other name you use with `--host desktop.example.com`. A service listening on a loopback address accepts only loopback addresses, `localhost` and the names in `--host`.

Other requests get a 403 page that says which check failed. The service log names each refused address and host name once. A reverse proxy on the same machine counts as this machine, so it must limit its own visitors.

With Docker, set the options in `compose.yaml`, for example `command: ["stream", "--allow", "tailscale,192.168.1.0/24"]`.

### GPU video

wincontrol hands the desktop it draws to host FFmpeg as raw frames, or, with a host-network bridge, FFmpeg captures the FreeRDP window from the bridge's X display. Either way FFmpeg uses the GPU through VAAPI on `/dev/dri/renderD128`:

- The browser viewer plays H.264 encoded by the GPU. Browser viewers in the same video mode share one encoder, and a viewer that joins later starts with the current picture. A viewer whose connection is slower than the video moves to the JPEG viewer, which skips frames, until its page is reloaded.
- The webcam receives NV12 frames converted on the GPU.

Browser video has two modes. The **Video** button in the viewer switches between them for that browser, and `--video diff|full` sets the mode for viewers that have not chosen:

- `diff` (the default, shown as **changes only**) sends a frame only when the desktop changed. Keyframes, which carry the full image, come every ten seconds of sent video. The GPU compares each captured frame with the one before it, through the Vulkan `scdet_vulkan` filter, so the comparison costs little CPU. Its measure misses a change smaller than about eight inverted pixels, so a frame is also sent four times a second; such a change shows within a quarter of a second, and an idle desktop costs about 6 kbit/s. If FFmpeg or the GPU driver lacks that filter, frames are compared exactly on the CPU instead, which uses about a fifth of a core more while a browser is watching.
- `full` (shown as **every frame**) sends every captured frame and a full image each second. It needs no comparison, so it uses slightly less CPU, and it costs 0.6 to 1 Mbit/s even when the desktop is idle.

Viewers in the same mode share one encoder. `/desktop.mp4?video=full` and `/desktop.mp4?video=diff` select a mode directly.

The user running the streamer needs access to the render node, usually through the `render` group, and an FFmpeg build with `h264_vaapi`. Check the encoder with:

```sh
ffmpeg -vaapi_device /dev/dri/renderD128 -f lavfi -i testsrc=size=1280x720 -frames:v 30 -vf format=nv12,hwupload -c:v h264_vaapi -f null -
```

Without a working GPU path, WinControl falls back to software and logs the reason:

- The browser viewer shows JPEG frames encoded on the CPU when the host has no VAAPI H.264 encoder, the desktop has an odd width or height, or the browser cannot play H.264 through Media Source Extensions. JPEG viewers receive changed frames immediately and refresh once a second when idle.
- The webcam converts frames on the CPU when VAAPI is unavailable. The webcam log line names the active path.
- For a bridge with an isolated X display, wincontrol captures JPEGs inside the container using ImageMagick, and the webcam reads the Motion JPEG feed. With wincontrol's own connection the webcam also reads the Motion JPEG feed.

`/stream.mjpeg` always uses CPU JPEG encoding, and its readers share one capture. The webcam format is NV12 on every path. Before the GPU path, it was YUYV; an application that kept the camera open across the upgrade needs to reopen it. A webcam that fell back to a software path returns to GPU conversion within a minute of the GPU working again.

## Browser input

The viewer scales the desktop to fill the window and keeps its shape. Open **Display** and choose **Actual size** to display one remote desktop pixel per CSS pixel. At 100% browser zoom, a 1920 × 1080 desktop spans the width of a 1920-point Mac display, including on Retina. Smaller windows scroll. Choose **Fit window** to see the entire desktop at once. The browser remembers the choice.

To control the desktop, run this on the WinControl host, using the viewer address you open in your browser:

```sh
wincontrol control-link http://my-server:8765
```

Open the private link once. The browser remembers access for that viewer address. Click the desktop to focus the remote keyboard, then type. Hold the left mouse button and drag to draw a selection box or move an item. Left, middle, and right clicks, the mouse wheel, two-finger trackpad scrolling, navigation keys, modifier shortcuts, and pasting text are supported. Scrolling moves the remote pointer to wherever you point and scrolls there. Shift with the wheel scrolls sideways, and Ctrl with the wheel still zooms the page. Amber appears only while the desktop is receiving your input: around the picture, on its small picture and on the **Control** button. **Watch** stops your input and **Control** resumes it. When video stops arriving, the viewer dims the last frame and holds input until the picture is live again. The base viewer URL opens in viewing mode in browsers that have not opened the private link.

Two options sit under **Mouse**, and each browser remembers its own:

- **Follow my pointer** makes the desktop's pointer follow yours as it moves over the picture, so menus and buttons react to hovering. Without it the pointer moves only when you click or drag.
- **Glide to clicks** makes the desktop's pointer glide to a new place instead of jumping there. The glide starts and stops gently, bows slightly off the straight line, and takes up to 0.4 seconds for a long trip. It applies to clicks, the start of a drag, and followed movement of 16 pixels or more.

The link grants input access to its holder. The service uses HTTP, which Tailscale encrypts between devices. On another network, use a protected tunnel. Input travels over one WebSocket per viewer and runs in the order sent. Clicks are rejected if the desktop dimensions have changed since the displayed frame. After a failed input, the viewer shows the reason and the server discards whatever that viewer sent before it saw the failure. A viewer that disconnects during a drag releases the mouse button.

Use **Desktop resolution** under **Display** to change the remote desktop itself. Choose a preset, select **Match this window**, or choose **Custom…** and enter dimensions. If Windows cannot resize the live session, **Apply and reconnect** requests the size at connection time. WinControl remembers the last applied size for that target while the service runs. Edit a saved desktop's resolution to set its default across service restarts.

If another RDP client takes over the session, click **Take over session** on the waiting screen to reclaim it using the configured account. It can disconnect the other client. To select a resolution before reclaiming the session, choose it under **Display** and select **Apply and take over**.

### Listen to Windows

Open the private control link and click **Sound off** to start listening to the Windows desktop on your device. Click **Sound on** to mute this tab. Sound uses the built-in RDP connection. Windows must allow Remote Desktop audio playback.

### Upload files to Windows

Click **Send file** in the viewer, choose a file, and open the returned path in Windows File Explorer. Pi and other command-line clients can use `wincontrol upload FILE`. The command prints the path, for example `\\tsclient\Uploads\report.pdf`.

WinControl redirects an isolated **Uploads** drive into its built-in RDP connection. Copy files to a Windows folder to keep them after that connection ends. A host must allow RDP drive redirection. Each upload accepts up to 512 MiB, and the Docker wrapper reads source files under your home directory or `/tmp`.

## Saved desktops

Open **Desktops** from the viewer to add, edit, search, and connect to Windows and Linux computers. **Open now** shows a live picture of each connected desktop, and **Not connected** lists the rest. To add one, choose **Add desktop**, then **Windows, over RDP** or **Linux, VNC over SSH**. Existing profiles use RDP. Each profile stores its connection type, address, username, and optional resolution. Windows profiles also store the domain and RDP password. Linux profiles use the SSH login and an optional VNC password. Profiles are stored in a private `hosts.json` beside `rdp.conf`. Each open session reads its own saved credentials on reconnect. [Working with multiple desktops](#working-with-multiple-desktops) explains the session controls and startup choice. Profile management requires the private control link and a direct stream service.

**Scan**, beside the form, checks a private IPv4 subnet of /24 or smaller from the WinControl server. It looks for Windows on port 3389 and SSH on port 22. An SSH result identifies a candidate Linux host. Its loopback VNC listener is checked when you connect. The scan uses up to 64 concurrent probes. A typical scan completes within four seconds. Choose a result to fill in its address and type, then enter its credentials and save it.

## Connecting to Linux

Under **Desktops**, choose **Add desktop**, then **Linux, VNC over SSH**. Enter the SSH hostname or IP address, the SSH username, and the VNC port on the remote machine (default 5900). The optional port in the **SSH address** field is the SSH port. A VNC password, when required, belongs in the separate **VNC password** field.

WinControl uses OpenSSH as the account running the stream service. Confirm that account can sign in with a key or agent and has verified the SSH host key in its known-hosts file. The Docker image includes the SSH client and Compose mounts the service user's home directory. An agent-only key also needs its agent socket and `SSH_AUTH_SOCK` in the container.

For example, with x11vnc serving the Linux console on remote loopback, check the SSH login from the WinControl host:

```sh
ssh -o BatchMode=yes -o StrictHostKeyChecking=yes demo@192.168.1.30 true
```

Alternatively, configure the service in `~/.config/wincontrol/rdp.conf`:

```
mode = vnc
host = 192.168.1.30
user = demo
vnc-port = 5900
# Optional if the VNC server requires a password. Use a mode-0600 file.
password-file = ~/.config/wincontrol/vnc-password
# Optional. Omitting size keeps the current console size.
size = 1536x960
```

The browser defaults to **Lossless** video for Linux. It receives the VNC desktop’s original RGB values and updates only the region that changed. **Actual size** maps each desktop pixel to one CSS pixel. **Fit window** resizes the picture to the window. **Display** also offers compressed video for high-motion content or slower links: **Changes only** and **Every frame**.

At whole-number display scales, the viewer copies pixels exactly. For fractional enlargements, it smooths uneven strokes and lightly sharpens text and icons. During large changes such as scrolling, sharpening resumes when the picture settles. Views above 16 megapixels use smooth scaling alone to limit browser memory use.

The service connects to the remote loopback listener through an SSH tunnel. It supports RFB 3.3, 3.7 and 3.8, shared sessions, and classic VNC password authentication. An open saved profile overrides the settings file for that session. If VNC shows a virtual machine console, SSH-based uploads, audio and display resizing address the SSH host. Use RDP to the guest for Windows drive redirection.

- **Desktop resolution** selects an existing XRandR mode on the X display accessible to the SSH account (`DISPLAY`, default `:0`). It changes the console for everyone viewing that display.
- **Sound** streams the default playback monitor over SSH. The desktop account needs `pactl` and `parec` with a PulseAudio or PipeWire-Pulse server. WinControl tries to start PulseAudio on demand when the default sink is unavailable.
- **Send file** and `wincontrol upload FILE` save files in the SSH user's `~/Uploads` directory and return the absolute remote path. Files persist after disconnect. Existing files are preserved.

## Connecting to Windows

`wincontrol stream` connects to Windows as soon as it starts, using the FreeRDP library inside wincontrol: no container, X display or separate FreeRDP program. It draws the desktop in memory, sends video from there, and sends mouse and keyboard input straight to Windows. The other commands, and the viewer, go through it.

Settings live in `~/.config/wincontrol/rdp.conf`, or the file named by `WINCONTROL_RDP_CONFIG`, one `key = value` per line:

```
# Name or address, with :port when not 3389.
host = 192.168.1.20
user = alice
password-file = ~/.config/wincontrol/rdp-password
# The rest are optional.
domain = OFFICE
# Desktop size. The default is 1536x960.
size = 1536x960
```

Comments go on their own lines: everything after `=` is the value.

The password comes from `WINCONTROL_RDP_PASSWORD`, then `password` or `password-file` in the file, then `WINDOWS_RDP_PASSWORD`. A file that holds the password must not be readable by other users. `WINCONTROL_RDP_HOST`, `WINCONTROL_RDP_USER` and `WINCONTROL_RDP_DOMAIN` override the file. For `wincontrol stream` running as a service, the variables must be in the service's environment, for example with `systemctl --user import-environment WINCONTROL_RDP_PASSWORD` before starting it, or use `password-file`. The password never appears on a command line or in a log.

The service keeps the connection up. When it drops, for example when Windows restarts or the network fails, the service connects again, waiting a little longer after each failure, up to 30 seconds. A sign-out counts as a drop too, since restarting Windows signs the session out first; connecting again signs in afresh. It does not try again when retrying cannot help or could lock the account: a rejected password, a locked or disabled account, a changed certificate, another connection taking over the session, or the session being disconnected from within Windows. The viewer's waiting screen then says why, and commands fail at once with the reason instead of waiting. `wincontrol reconnect`, or **Reconnect** in the viewer, connects again at once. Reconnecting a live desktop asks first; programs on the desktop keep running.

The viewer shows **Reconnect** under **Display**, and **Reconnect now** on the waiting screen when the desktop is away, once the settings are complete and the page has the control link.

wincontrol trusts a server's certificate the first time and refuses a different one later; it keeps the certificates in `~/.config/wincontrol/freerdp/server`. Windows renews its own RDP certificate from time to time, so a refusal is usually harmless, but it can also mean the connection is being intercepted. The viewer then asks whether to trust the new certificate; on the command line, run `wincontrol reconnect --trust-new-certificate`.

Keyboard input uses US keyboard scancodes, and characters outside ASCII are typed as Unicode; `key` also takes a single such character or a Unicode keysym like `U20AC`, without modifiers. Lock keys are turned off when the connection starts, and typed letters come out as written even if Caps Lock is turned on later. Sound and the **Uploads** drive are connected; the Windows clipboard is not.

### Bridge container

Add `mode = bridge` to the settings to use a FreeRDP window in a Docker bridge container instead, or name `--container` or `--display` on a command. The stream service then shows the bridge's window, and `wincontrol reconnect` and the viewer's **Reconnect** button run FreeRDP (`xfreerdp3`) in the bridge container and wait until its window shows the desktop. A reconnect:

1. starts the bridge container if it is stopped, or creates it from `image` if it is missing, with host networking;
2. stops any FreeRDP client still running there, because Windows may allow the user only one session;
3. starts Xvfb on the bridge display if nothing answers on it;
4. starts FreeRDP at the display's size, or at `size`, with automatic reconnection for short network drops.

Two settings apply only to the bridge:

```
# Used only to create a missing bridge container.
image = my-rdp-bridge:latest
# Extra FreeRDP arguments, one per line.
option = /gfx
```

The arguments, password included, reach FreeRDP through a pipe: never a command line, a log or a file in the container. FreeRDP's output is in `/tmp/wincontrol-freerdp.log` inside the bridge. Because the old client is stopped first, a failed attempt leaves the desktop disconnected. The bridge's FreeRDP keeps its trusted certificates in the container, and the same certificate prompt applies.

## Screenshot details

Click **Screenshot** in the viewer to read Mirage’s scene description, detected objects, and recognized text. **Save JPG** downloads the frame Mirage analyzed and **Copy text** copies the recognized text. Expand **Mirage JSON** to see its structured output.

For CLI captures, add `--details` before the positional arguments:

```sh
wincontrol shot --details desktop.jpg > desktop.json
wincontrol click --shot menu.jpg --settle 500ms --details 61 38 > menu.json
```

With a filename, WinControl saves the screenshot first and prints the description to stdout. With `shot --details -`, stdout carries the JPEG and stderr carries its description. Explicit `.png` file paths select PNG and `.webp` selects lossless WebP. Both preserve desktop pixels. Use `wincontrol shot desktop.webp` for a smaller lossless file. If Mirage is unavailable, the browser runs local OCR on the same JPEG and labels the result. With OCR waits, match diagnostics go to stderr. Model boxes are normalized to 0–1000 on each axis. Scene labels and OCR are model predictions and can be inaccurate on small desktop text.

Install the optional engine with `uv tool install cactus-compute`. The tested version is 4.2.6. First use downloads the model and runtime. Subsequent image analysis runs locally using the cached files. [Cactus Mirage](https://cactuscompute.com/blog/mirage)
