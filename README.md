# wincontrol

A Go CLI for the Windows desktop displayed by the existing FreeRDP Docker bridge. It runs from Linux and uses the bridge's active Windows session. The bridge must be running with FreeRDP visible on its X display and have `xdotool`, ImageMagick `import`, Tesseract, and GNU `timeout` installed.

## Build

From this directory, with Go 1.23 or later and Docker CLI access:

```sh
go build -o "$HOME/.local/bin/wincontrol" .
wincontrol status
```

## Commands

Run from the directory where you want relative screenshot paths to resolve. For example, from the QuickBooks project:

```sh
cd ~/GODEV/quickbooks-go
wincontrol click --settle 2s --shot data/D03-N2-15-editmenu.png 61 38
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
wincontrol type 'QuickBooks'
wincontrol shot /tmp/windows.png
```

Coordinates are relative to the FreeRDP window's top-left corner. `find` prints matching word or line centers, confidence, and text. Patterns are case-insensitive Go regular expressions. `wait` and `--wait-for` poll fresh frames and optionally save the first matching frame. Use a pattern specific to the new screen or dialog if the same text is already visible before an action. Screenshot output can go to stdout with `--shot -` or `shot -`.

The command deadline defaults to 30 seconds and covers input, capture, and OCR. Screenshots are streamed from the bridge and written atomically. Input is sent once, and waiting for text only repeats capture and OCR.

Use `wincontrol --help` for the command reference. Set `--container` or `--display` before the command to select another bridge.

## Live desktop and virtual webcam

Run `wincontrol stream` to serve the desktop at `http://HOST:8765/` and attach a Linux virtual webcam when it becomes available. The default listener is `0.0.0.0:8765`. Anyone who can reach the port can view the desktop. The viewer supports full screen. Video applications can also read the Motion JPEG feed at `/stream.mjpeg`.

```sh
wincontrol stream --listen 0.0.0.0:8765 --fps 60
```

On this Linux host, create the camera for the current boot with the installed v4l2loopback driver:

```sh
sudo modprobe v4l2loopback video_nr=10 card_label='WinControl RDP' exclusive_caps=1
```

The running streamer detects the device by its card label and starts feeding it automatically. Select **WinControl RDP** in a webcam picker or open `/dev/video10` in a V4L2 application. With exclusive capabilities enabled the camera advertises capture support after the producer attaches. The user running the streamer needs write access to the device. [v4l2loopback device options](https://github.com/v4l2loopback/v4l2loopback#options)

If a newly created loopback camera advertises 30 FPS to webcam applications, run `v4l2-ctl -d /dev/video10 --set-parm 60` after the streamer attaches. Use the same rate as the stream.

Use `--device /dev/videoN` to select an existing loopback device, or `--device off` for the viewer alone. Use `--listen 127.0.0.1:8765` for a local-only viewer. The stream runs until interrupted. Capture starts when a viewer or webcam subscribes and stops after the last reader disconnects.

Host FFmpeg provides the webcam output and captures the FreeRDP window on a host-network bridge. For a bridge with an isolated X display, wincontrol captures JPEGs inside the container using ImageMagick. All readers share the same capture. The default target is 60 FPS. Set `--fps` to any integer from 1 to 60 to adjust it. The browser receives changed frames immediately and refreshes once a second when idle. The FPS counter reports frames sent to that viewer in the last second. The virtual webcam and the Motion JPEG endpoint receive the continuous feed.

## Browser input

The viewer renders one desktop pixel per CSS pixel. Smaller windows scroll to reveal the rest of the desktop. Full screen keeps the same dimensions.

To control the desktop, run this on the WinControl host, using the viewer address you open in your browser:

```sh
wincontrol control-link http://192.168.97.190:8765
```

Open the private link once. The browser remembers access for that viewer address. Click the desktop to focus the remote keyboard, then type. Hold the left mouse button and drag to draw a selection box or move an item. Left, middle, and right clicks, navigation keys, modifier shortcuts, and pasting text are supported. **Release input** returns the tab to viewing. The base viewer URL opens in viewing mode in browsers that have not opened the private link.

The link grants input access to its holder. The service uses HTTP on the configured LAN listener. Use a trusted network or a protected tunnel. Input requests run in order, and clicks are rejected if the desktop dimensions have changed since the displayed frame.

## Screenshot details

Click **Screenshot** in the viewer to read Mirage’s scene description, detected objects, and recognized text. **Save JPG** downloads the frame Mirage analyzed. Expand **Mirage JSON** to see its structured output.

For CLI captures, add `--details` before the positional arguments:

```sh
wincontrol shot --details desktop.jpg > desktop.json
wincontrol click --shot menu.jpg --settle 500ms --details 61 38 > menu.json
```

With a filename, WinControl saves the screenshot first and prints the description to stdout. With `shot --details -`, stdout carries the JPEG and stderr carries its description. Explicit `.png` file paths select PNG and `.webp` selects lossless WebP. Both preserve desktop pixels. Use `wincontrol shot desktop.webp` for a smaller lossless file. If Mirage is unavailable, the browser runs local OCR on the same JPEG and labels the result. With OCR waits, match diagnostics go to stderr. Model boxes are normalized to 0–1000 on each axis. Scene labels and OCR are model predictions and can be inaccurate on small desktop text.

Install the optional engine with `uv tool install cactus-compute`. The tested version is 4.2.6. First use downloads the model and runtime. Subsequent image analysis runs locally using the cached files. [Cactus Mirage](https://cactuscompute.com/blog/mirage)
