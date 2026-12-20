package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Where FreeRDP connects. Read from the config file, with environment
// variables taking precedence, each time a connection starts.
type rdpConfig struct {
	host, user, domain, password string
	// The bridge container is created from this image when it is missing.
	image string
	// WIDTHxHEIGHT for a display wincontrol starts, and for the session.
	size    string
	options []string
	// direct: wincontrol connects itself. bridge: FreeRDP runs in the bridge
	// container. Empty means direct when this build includes FreeRDP.
	vncPort   int
	mode      string
	profileID string
}

func rdpConfigPath() (string, error) {
	if path := os.Getenv("WINCONTROL_RDP_CONFIG"); path != "" {
		return path, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "wincontrol", "rdp.conf"), nil
}

var rdpSize = regexp.MustCompile(`^[1-9][0-9]{2,4}x[1-9][0-9]{2,4}$`)

// A password may only come from a file that other users cannot read.
func readPrivate(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds a password, so it must not be readable by other users (chmod 600 %s)", path, path)
	}
	return os.ReadFile(path)
}

func loadRDPConfig() (rdpConfig, error) {
	return loadRDPConfigFor("")
}

// Every retry reads the same saved profile, even if the next startup
// desktop has changed. Bridge mode still uses the selected profile.
func loadRDPConfigFor(profile string) (rdpConfig, error) {
	var c rdpConfig
	path, err := rdpConfigPath()
	if err != nil {
		return c, err
	}
	file, err := os.Open(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	if file != nil {
		defer file.Close()
		lines := bufio.NewScanner(file)
		for n := 1; lines.Scan(); n++ {
			line := strings.TrimSpace(lines.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, value, ok := strings.Cut(line, "=")
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			if !ok || value == "" {
				return c, fmt.Errorf("%s:%d: expected key = value", path, n)
			}
			switch key {
			case "host":
				c.host = value
			case "user":
				c.user = value
			case "domain":
				c.domain = value
			case "image":
				c.image = value
			case "size":
				c.size = value
			case "mode":
				if value != "direct" && value != "bridge" && value != "vnc" {
					return c, fmt.Errorf("%s:%d: mode must be direct, bridge or vnc", path, n)
				}
				if value == "direct" && !freerdpBuiltIn {
					return c, fmt.Errorf("%s:%d: this wincontrol was built without FreeRDP, so it cannot connect directly", path, n)
				}
				c.mode = value
			case "vnc-port":
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 || n > 65535 {
					return c, fmt.Errorf("%s:%d: invalid VNC port", path, n)
				}
				c.vncPort = n
			case "option":
				c.options = append(c.options, value)
			case "password":
				if _, err := readPrivate(path); err != nil {
					return c, err
				}
				c.password = value
			case "password-file":
				if strings.HasPrefix(value, "~/") {
					home, err := os.UserHomeDir()
					if err != nil {
						return c, err
					}
					value = filepath.Join(home, value[2:])
				}
				secret, err := readPrivate(value)
				if err != nil {
					return c, err
				}
				c.password = strings.TrimRight(string(secret), "\r\n")
			default:
				return c, fmt.Errorf("%s:%d: unknown setting %q", path, n, key)
			}
		}
		if err := lines.Err(); err != nil {
			return c, err
		}
	}
	if c.mode != "vnc" {
		for _, setting := range []struct {
			value *string
			names []string
		}{
			{&c.host, []string{"WINCONTROL_RDP_HOST"}},
			{&c.user, []string{"WINCONTROL_RDP_USER"}},
			{&c.domain, []string{"WINCONTROL_RDP_DOMAIN"}},
			{&c.password, []string{"WINCONTROL_RDP_PASSWORD"}},
		} {
			for _, name := range setting.names {
				if value := os.Getenv(name); value != "" {
					*setting.value = value
					break
				}
			}
		}
		// The variable this host's earlier bridge script used, when nothing more
		// specific gives a password.
		if c.password == "" {
			c.password = os.Getenv("WINDOWS_RDP_PASSWORD")
		}
	}
	if err := applySavedHost(&c, profile); err != nil {
		return c, err
	}
	// FreeRDP reads one argument per line.
	for _, value := range append([]string{c.host, c.user, c.domain, c.password, c.image, c.size}, c.options...) {
		if strings.ContainsAny(value, "\r\n\x00") {
			return c, errors.New("RDP settings cannot contain line breaks")
		}
	}
	if c.size != "" && !rdpSize.MatchString(c.size) {
		return c, fmt.Errorf("RDP size %q must be WIDTHxHEIGHT, such as 1536x960", c.size)
	}
	for _, option := range c.options {
		lower := strings.ToLower(option)
		if !strings.HasPrefix(option, "/") && !strings.HasPrefix(option, "+") && !strings.HasPrefix(option, "-") ||
			strings.HasPrefix(lower, "/args-from") || strings.HasPrefix(lower, "/p:") || strings.HasPrefix(lower, "/v:") ||
			strings.HasPrefix(lower, "/u:") || strings.HasPrefix(lower, "/d:") || strings.HasPrefix(lower, "/size:") ||
			strings.HasPrefix(lower, "/port:") {
			return c, fmt.Errorf("RDP option %q is not allowed: use host (with :port), user, domain, password and size for those", option)
		}
	}
	return c, nil
}

// Reads only the mode setting, so commands that need no credentials never
// read a password. Returns "" when the file or the setting is missing.
func rdpMode() (string, error) {
	path, err := rdpConfigPath()
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	mode := ""
	lines := bufio.NewScanner(file)
	for n := 1; lines.Scan(); n++ {
		key, value, _ := strings.Cut(strings.TrimSpace(lines.Text()), "=")
		if strings.TrimSpace(key) != "mode" {
			continue
		}
		switch mode = strings.TrimSpace(value); mode {
		case "bridge", "vnc":
		case "direct":
			if !freerdpBuiltIn {
				return "", fmt.Errorf("%s:%d: this wincontrol was built without FreeRDP, so it cannot connect directly", path, n)
			}
		default:
			return "", fmt.Errorf("%s:%d: mode must be direct, bridge or vnc", path, n)
		}
	}
	return mode, lines.Err()
}

// Reports whether a mode setting means connecting directly.
func directMode(mode string) bool {
	return mode == "vnc" || mode == "direct" || mode == "" && freerdpBuiltIn
}

// Reports what is missing before a connection can start, or "".
func (c rdpConfig) missing() string {
	var names []string
	if c.host == "" {
		names = append(names, "host")
	}
	if c.user == "" {
		names = append(names, "user")
	}
	if c.password == "" && c.mode != "vnc" {
		names = append(names, "password")
	}
	if len(names) == 0 {
		return ""
	}
	path, _ := rdpConfigPath()
	if c.mode == "vnc" {
		return fmt.Sprintf("VNC over SSH needs %s in %s", strings.Join(names, ", "), path)
	}
	return fmt.Sprintf("RDP reconnect needs %s: set them in %s or the WINCONTROL_RDP_* environment", strings.Join(names, ", "), path)
}

func (c rdpConfig) arguments() []string {
	args := []string{"/v:" + c.host, "/u:" + c.user}
	if c.domain != "" {
		args = append(args, "/d:"+c.domain)
	}
	args = append(args, "/p:"+c.password,
		// Trust the server's certificate the first time and refuse a changed one.
		"/cert:tofu", "/timeout:10000", "/log-level:WARN", "-clipboard", "/audio-mode:1",
		// Ride out short network drops without a new logon.
		"+auto-reconnect", "/auto-reconnect-max-retries:20")
	return append(args, c.options...)
}

// Runs in the bridge container with the FreeRDP arguments on stdin. It stops
// any client still running, since the server may allow this user only one
// session, starts the X display if nothing answers on it, then starts FreeRDP in its
// own session so it outlives this command. The arguments, password included,
// reach FreeRDP through a pipe from a shell builtin, never a command line or
// a file. Prints FreeRDP's process id.
const rdpLaunchScript = `
set -eu
display=$1 size=$2
# One start at a time, whoever asks: the CLI, the viewer or another server.
exec 9>/tmp/wincontrol-rdp.lock
flock -w 10 9 || { echo "another reconnect is still starting FreeRDP" >&2; exit 5; }
clients() {
	for stat in /proc/[0-9]*/stat; do
		read -r pid rest 2>/dev/null < "$stat" || continue
		name=${rest#(}
		name=${name%%)*}
		state=${rest##*) }
		state=${state%% *}
		case "$name" in xfreerdp|xfreerdp3) [ "$state" = Z ] || echo "$pid" ;; esac
	done
}
old=$(clients)
if [ -n "$old" ]; then
	kill $old 2>/dev/null || true
	n=0
	while [ -n "$(clients)" ] && [ $n -lt 30 ]; do sleep 0.1; n=$((n + 1)); done
	old=$(clients)
	if [ -n "$old" ]; then kill -9 $old 2>/dev/null || true; sleep 0.3; fi
fi
# Start the X display when nothing answers on it, clearing what a stopped
# server left behind.
if ! xdotool getdisplaygeometry >/dev/null 2>&1; then
	case "$display" in
	:[0-9]*) ;;
	*) echo "the X display $display does not answer" >&2; exit 3 ;;
	esac
	number=${display#:}
	number=${number%%.*}
	rm -f "/tmp/.X$number-lock" "/tmp/.X11-unix/X$number"
	setsid Xvfb ":$number" -screen 0 "${size:-1536x960}x24" -nolisten tcp </dev/null >/tmp/wincontrol-xvfb.log 2>&1 9>&- &
	n=0
	until xdotool getdisplaygeometry >/dev/null 2>&1; do
		n=$((n + 1))
		[ $n -lt 50 ] || { echo "the X display $display did not start" >&2; exit 3; }
		sleep 0.1
	done
fi
if [ -z "$size" ]; then
	geometry=$(xdotool getdisplaygeometry)
	size=$(echo "$geometry" | tr ' ' x)
fi
client=$(command -v xfreerdp3 || command -v xfreerdp || true)
[ -n "$client" ] || { echo "FreeRDP (xfreerdp3) is not installed in the bridge" >&2; exit 4; }
args=$(cat)
printf '%s\n' "$args" "/size:$size" | setsid "$client" /args-from:stdin >/tmp/wincontrol-freerdp.log 2>&1 9>&- &
echo $! > /tmp/wincontrol-freerdp.pid
echo $!
`

// Reports whether a FreeRDP process is still alive, and otherwise its log.
// A client asking whether to trust a changed certificate waits for an answer
// that never comes, so it is stopped and reported. A later reconnect may have
// replaced the client; the newer one is then reported.
const rdpCheckScript = `
current=$(cat /tmp/wincontrol-freerdp.pid 2>/dev/null || true)
if [ -n "$current" ] && [ "$current" != "$1" ]; then echo "replaced $current"; exit 0; fi
state=$(cut -d' ' -f3 "/proc/$1/stat" 2>/dev/null || echo gone)
if [ "$state" != gone ] && [ "$state" != Z ]; then
	if grep -q 'Do you trust the above certificate' /tmp/wincontrol-freerdp.log 2>/dev/null; then
		kill "$1" 2>/dev/null || true
		echo changed
	else
		echo running
	fi
	exit 0
fi
echo exited
tail -n 40 /tmp/wincontrol-freerdp.log 2>/dev/null || true
`

// The certificate the server presented differs from the one trusted before.
var errCertificateChanged = errors.New("the RDP server's certificate changed since the last connection")

// Removes the certificate FreeRDP trusted for this host, so the next
// connection trusts whichever the server presents.
func (b bridge) forgetCertificate(ctx context.Context, c rdpConfig) error {
	host, port := c.host, "3389"
	if h, p, ok := strings.Cut(c.host, ":"); ok && !strings.Contains(p, ":") {
		host, port = h, p
	}
	// FreeRDP names the file after the host in lower case.
	name := strings.ToLower(host) + "_" + port + ".pem"
	if strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".") {
		return fmt.Errorf("unexpected RDP host %q", c.host)
	}
	_, err := b.run(ctx, nil, "sh", "-c", `rm -f "$HOME/.config/freerdp/server/$1"`, "wincontrol-rdp", name)
	return err
}

// Makes sure the bridge container runs, creating it when an image is set.
func (b bridge) ensureContainer(ctx context.Context, image string) error {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", b.container).CombinedOutput()
	switch {
	case err == nil && strings.TrimSpace(string(out)) == "true":
		return nil
	case err == nil:
		if out, err := exec.CommandContext(ctx, "docker", "start", b.container).CombinedOutput(); err != nil {
			return fmt.Errorf("start the bridge container %s: %s", b.container, strings.TrimSpace(string(out)))
		}
		return nil
	case strings.Contains(strings.ToLower(string(out)), "no such"):
		if image == "" {
			return fmt.Errorf("the bridge container %s does not exist; set image in the RDP config to create it", b.container)
		}
		// Host networking lets wincontrol capture the display directly; init
		// reaps the clients that each reconnect replaces.
		out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--init", "--name", b.container, "--network", "host",
			"--shm-size", "256m", image, "sleep", "infinity").CombinedOutput()
		if err != nil {
			return fmt.Errorf("create the bridge container %s from %s: %s", b.container, image, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return fmt.Errorf("inspect the bridge container %s: %s", b.container, strings.TrimSpace(string(out)))
	}
}

// Starts a new FreeRDP session in the bridge, replacing any client already
// running, and waits until its window is on the display.
func (b bridge) reconnectRDP(ctx context.Context, c rdpConfig, trustNew bool) error {
	if c.mode == "vnc" {
		return errors.New("VNC over SSH requires the direct stream service")
	}
	if problem := c.missing(); problem != "" {
		return errors.New(problem)
	}
	if err := b.ensureContainer(ctx, c.image); err != nil {
		return err
	}
	if trustNew {
		if err := b.forgetCertificate(ctx, c); err != nil {
			return fmt.Errorf("forget the trusted certificate: %w", err)
		}
	}
	launch, stop := context.WithTimeout(ctx, 15*time.Second)
	out, err := b.run(launch, []byte(strings.Join(c.arguments(), "\n")+"\n"), "sh", "-c", rdpLaunchScript, "wincontrol-rdp", b.display, c.size)
	stop()
	if err != nil {
		return fmt.Errorf("start FreeRDP: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return errors.New("start FreeRDP: no process id")
	}
	pid := fields[len(fields)-1]
	for {
		probe := b
		if probe.connect(ctx) == nil {
			return nil
		}
		check, stop := context.WithTimeout(ctx, 5*time.Second)
		out, err := b.run(check, nil, "sh", "-c", rdpCheckScript, "wincontrol-rdp", pid)
		stop()
		if err == nil && strings.HasPrefix(string(out), "exited") {
			return fmt.Errorf("FreeRDP could not connect to %s: %s", c.host, rdpFailure(string(out), c.password))
		}
		if fields := strings.Fields(string(out)); err == nil && len(fields) == 2 && fields[0] == "replaced" {
			// Another reconnect started a newer client; wait for that one.
			pid = fields[1]
			continue
		}
		if err == nil && strings.HasPrefix(string(out), "changed") {
			return fmt.Errorf("%w (%s). FreeRDP refused it. If the change is expected, for example after Windows renewed it, trust the new certificate", errCertificateChanged, c.host)
		}
		if err := pause(ctx, 500*time.Millisecond); err != nil {
			return fmt.Errorf("FreeRDP started but its window did not appear in time; it keeps trying (log: /tmp/wincontrol-freerdp.log in %s)", b.container)
		}
	}
}

var rdpErrorLine = regexp.MustCompile(`ERRCONNECT_[A-Z_]+|ERRINFO_[A-Z_]+|\[ERROR\].*`)

// Summarizes why FreeRDP exited from the end of its log.
func rdpFailure(log, password string) string {
	if password != "" {
		log = strings.ReplaceAll(log, password, "<password>")
	}
	switch {
	case strings.Contains(log, "ERRCONNECT_LOGON_FAILURE"), strings.Contains(log, "STATUS_LOGON_FAILURE"):
		return "Windows rejected the user name or password"
	case strings.Contains(log, "ERRCONNECT_ACCOUNT_LOCKED_OUT"):
		return "the Windows account is locked out"
	case strings.Contains(log, "ERRCONNECT_DNS_NAME_NOT_FOUND"):
		return "the host name was not found"
	case strings.Contains(log, "ERRCONNECT_CONNECT_TRANSPORT_FAILED"), strings.Contains(log, "ERRCONNECT_CONNECT_FAILED"):
		return "the host did not accept a connection on the RDP port"
	}
	var seen []string
	for _, line := range strings.Split(log, "\n") {
		if found := rdpErrorLine.FindString(line); found != "" && !strings.Contains(strings.Join(seen, "\n"), found) {
			seen = append(seen, strings.TrimSpace(found))
		}
	}
	if len(seen) > 3 {
		seen = seen[len(seen)-3:]
	}
	if len(seen) == 0 {
		return "FreeRDP exited without an error message"
	}
	return strings.Join(seen, "; ")
}
