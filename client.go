package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// What a command needs from the desktop, whether the bridge container shows
// it or the stream service holds the RDP connection.
type desktop interface {
	// One line saying what is connected.
	describe(ctx context.Context) (string, error)
	size(ctx context.Context) (width, height int, err error)
	screenshot(ctx context.Context, format string) ([]byte, error)
	// action is move, click, or dbl.
	point(ctx context.Context, action string, x, y int) error
	keys(ctx context.Context, keys ...string) error
	text(ctx context.Context, text string, delay int) error
	ocr(ctx context.Context, image []byte, options ...string) ([]byte, error)
}

func (b *bridge) describe(ctx context.Context) (string, error) {
	width, height, err := b.dimensions(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %s window=%s %dx%d", b.container, b.display, b.window, width, height), nil
}

func (b *bridge) size(ctx context.Context) (int, int, error) {
	return b.dimensions(ctx)
}

func (b *bridge) point(ctx context.Context, action string, x, y int) error {
	input := []string{"xdotool", "mousemove", "--window", b.window, strconv.Itoa(x), strconv.Itoa(y)}
	switch action {
	case "click":
		input = append(input, "click", "1")
	case "dbl":
		input = append(input, "click", "--repeat", "2", "--delay", "120", "1")
	}
	_, err := b.run(ctx, nil, input...)
	return err
}

func (b *bridge) keys(ctx context.Context, keys ...string) error {
	return b.sendKeys(ctx, keys...)
}

func (b *bridge) text(ctx context.Context, text string, delay int) error {
	return b.sendText(ctx, text, delay)
}

// Reaches the RDP connection that the stream service holds.
type serviceClient struct {
	base   *url.URL
	token  string
	bridge bridge // for text recognition when the host has no Tesseract
	client http.Client
}

func newServiceClient(address string, b bridge) (*serviceClient, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("--viewer must be the stream service's URL, such as http://127.0.0.1:8765")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	token, err := b.controlToken(port, false)
	if err != nil {
		return nil, fmt.Errorf("read the control credential of the stream service on port %s (is wincontrol stream running?): %w", port, err)
	}
	u.Path = ""
	// Never follow a redirect to a different desktop or forward its credential.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &serviceClient{base: u, token: token, bridge: b, client: client}, nil
}

func (s *serviceClient) do(ctx context.Context, method, path string, body any) ([]byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, s.base.String()+path, reader)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("X-WinControl-Control", s.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := s.client.Do(request)
	if err != nil {
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" {
			return nil, nil, fmt.Errorf("the wincontrol stream service is not running at %s (it holds the desktop connection): %w", s.base, err)
		}
		return nil, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 256<<20))
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode/100 != 2 {
		return nil, response.Header, &serviceError{status: response.StatusCode, message: strings.TrimSpace(string(data))}
	}
	return data, response.Header, nil
}

type serviceError struct {
	status  int
	message string
}

func (e *serviceError) Error() string {
	return e.message
}

func (s *serviceClient) state(ctx context.Context) (directState, error) {
	var state directState
	data, _, err := s.do(ctx, http.MethodGet, "/api/state", nil)
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	return state, err
}

func (s *serviceClient) reconnectCommand() string {
	if s.base.Path != "" {
		return "wincontrol --session " + strings.TrimPrefix(s.base.Path, "/s/") + " reconnect"
	}
	return "wincontrol reconnect"
}

// Waits for the connection, which can be starting or coming back.
func (s *serviceClient) connected(ctx context.Context) (directState, error) {
	for {
		state, err := s.state(ctx)
		if err != nil {
			return state, err
		}
		if state.Connected {
			return state, nil
		}
		if state.Waiting {
			// The service will not try again on its own.
			if state.CertificateChanged {
				return state, fmt.Errorf("%s: run %s --trust-new-certificate", state.Problem, s.reconnectCommand())
			}
			return state, fmt.Errorf("%s: run %s", state.Problem, s.reconnectCommand())
		}
		if pause(ctx, 250*time.Millisecond) != nil {
			if state.Problem != "" {
				return state, errors.New(state.Problem)
			}
			return state, errNotConnected
		}
	}
}

func (s *serviceClient) describe(ctx context.Context) (string, error) {
	state, err := s.connected(ctx)
	if err != nil {
		return "", err
	}
	method := "direct"
	if state.Protocol == "vnc" {
		method = "VNC over SSH"
	}
	return fmt.Sprintf("%s %s as %s %dx%d", method, state.Host, state.User, state.Width, state.Height), nil
}

func (s *serviceClient) size(ctx context.Context) (int, int, error) {
	state, err := s.connected(ctx)
	return state.Width, state.Height, err
}

func (s *serviceClient) screenshot(ctx context.Context, format string) ([]byte, error) {
	if _, err := s.connected(ctx); err != nil {
		return nil, err
	}
	data, _, err := s.do(ctx, http.MethodGet, "/api/screenshot?format="+url.QueryEscape(format), nil)
	return data, err
}

func (s *serviceClient) input(ctx context.Context, input apiInput) error {
	if _, err := s.connected(ctx); err != nil {
		return err
	}
	_, _, err := s.do(ctx, http.MethodPost, "/api/input", input)
	return err
}

func (s *serviceClient) point(ctx context.Context, action string, x, y int) error {
	return s.input(ctx, apiInput{Action: action, X: x, Y: y})
}

func (s *serviceClient) keys(ctx context.Context, keys ...string) error {
	return s.input(ctx, apiInput{Action: "key", Keys: keys})
}

func (s *serviceClient) text(ctx context.Context, text string, delay int) error {
	return s.input(ctx, apiInput{Action: "type", Text: text, Delay: delay})
}

func (s *serviceClient) ocr(ctx context.Context, image []byte, options ...string) ([]byte, error) {
	return s.bridge.ocr(ctx, image, options...)
}

func (s *serviceClient) reconnect(ctx context.Context, trust bool) error {
	path := "/rdp/reconnect"
	if trust {
		path += "?trust=new"
	}
	_, header, err := s.do(ctx, http.MethodPost, path, nil)
	if err != nil && header.Get("X-WinControl-Certificate") == "changed" {
		return fmt.Errorf("%w: %s", errCertificateChanged, strings.TrimPrefix(err.Error(), errCertificateChanged.Error()+": "))
	}
	return err
}
