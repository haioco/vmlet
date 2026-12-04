package qemu

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Client is a minimal QMP client. QMP is line-delimited JSON over a Unix
// socket; a full SDK is unnecessary and would add a dependency to the host
// agent for four commands.
type Client struct {
	conn    io.ReadWriteCloser
	reader  *bufio.Reader
	writeMu sync.Mutex
	nextID  int
}

type qmpGreeting struct {
	QMP struct {
		Version struct {
			QEMU struct {
				Major int `json:"major"`
				Minor int `json:"minor"`
				Micro int `json:"micro"`
			} `json:"qemu"`
		} `json:"version"`
		Capabilities []string `json:"capabilities"`
	} `json:"QMP"`
}

type qmpCommand struct {
	Execute   string      `json:"execute"`
	Arguments interface{} `json:"arguments,omitempty"`
	ID        string      `json:"id,omitempty"`
}

type qmpResponse struct {
	Return interface{} `json:"return,omitempty"`
	Error  *qmpError   `json:"error,omitempty"`
	Event  string      `json:"event,omitempty"`
	ID     string      `json:"id,omitempty"`
}

type qmpError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// Dial connects to a QEMU QMP Unix socket and consumes the greeting.
func Dial(path string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return nil, fmt.Errorf("qmp dial %s: %w", path, err)
	}
	return NewClient(conn)
}

// NewClient wraps an already-connected transport. It is exported so tests can
// exercise the protocol over net.Pipe without a QEMU process.
func NewClient(conn io.ReadWriteCloser) (*Client, error) {
	c := &Client{conn: conn, reader: bufio.NewReaderSize(conn, 64*1024)}
	line, err := c.readLine()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("qmp greeting: %w", err)
	}
	var greeting qmpGreeting
	if err := json.Unmarshal(line, &greeting); err != nil {
		conn.Close()
		return nil, fmt.Errorf("qmp greeting is not JSON: %w", err)
	}
	if greeting.QMP.Version.QEMU.Major == 0 && len(greeting.QMP.Capabilities) == 0 {
		conn.Close()
		return nil, fmt.Errorf("qmp greeting missing QMP capabilities")
	}
	return c, nil
}

// Close closes the underlying transport.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Capabilities enters command mode. QEMU rejects every command except
// qmp_capabilities until this succeeds.
func (c *Client) Capabilities() error {
	_, err := c.Execute("qmp_capabilities", nil)
	return err
}

// Execute runs one QMP command and returns its "return" payload. Events that
// arrive before the response are skipped.
func (c *Client) Execute(command string, args interface{}) (json.RawMessage, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.nextID++
	id := fmt.Sprintf("vmlet-%d", c.nextID)
	payload, err := json.Marshal(qmpCommand{Execute: command, Arguments: args, ID: id})
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	if _, err := c.conn.Write(payload); err != nil {
		return nil, fmt.Errorf("qmp %s write: %w", command, err)
	}

	for {
		line, err := c.readLine()
		if err != nil {
			return nil, fmt.Errorf("qmp %s read: %w", command, err)
		}
		var resp qmpResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return nil, fmt.Errorf("qmp %s response: %w", command, err)
		}
		if resp.Event != "" {
			continue
		}
		if resp.ID != "" && resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("qmp %s: %s: %s", command, resp.Error.Class, resp.Error.Desc)
		}
		raw, err := json.Marshal(resp.Return)
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
}

// QueryStatus returns QEMU's run state, for example "running", "paused" or
// "shutdown".
func (c *Client) QueryStatus() (string, error) {
	raw, err := c.Execute("query-status", nil)
	if err != nil {
		return "", err
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return "", fmt.Errorf("query-status: %w", err)
	}
	return status.Status, nil
}

// SystemPowerdown asks the guest ACPI subsystem to shut down cleanly. It
// returns immediately; callers must poll QueryStatus and enforce a timeout.
func (c *Client) SystemPowerdown() error {
	_, err := c.Execute("system_powerdown", nil)
	return err
}

// Reset performs a hard reset.
func (c *Client) Reset() error {
	_, err := c.Execute("system_reset", nil)
	return err
}

// Quit terminates QEMU.
func (c *Client) Quit() error {
	_, err := c.Execute("quit", nil)
	return err
}

func (c *Client) readLine() ([]byte, error) {
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	return line, nil
}
