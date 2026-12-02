package voice

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
)

// The messages the bot writes to musoak-voice (voice/src/ipc.rs).
const (
	msgConnect    byte = 1
	msgAudio      byte = 2
	msgSpeaking   byte = 3
	msgDisconnect byte = 4
)

// ErrVoiceProcess is a write to a musoak-voice that is not running and could
// not be started.
var ErrVoiceProcess = errors.New("voice: the voice process is not running")

// voiceEvent is one line musoak-voice writes about a connection.
type voiceEvent struct {
	Guild       string  `json:"guild"`
	ID          uint64  `json:"id"`
	Event       string  `json:"event"`
	DaveVersion int     `json:"dave_version"`
	Ready       bool    `json:"ready"`
	Code        *uint16 `json:"code"`
	Reason      string  `json:"reason"`
}

// Process is musoak-voice, the Rust program that holds the bot's voice
// connections: Discord's voice gateway, the UDP socket, and DAVE with davey.
// One runs for the whole bot, started on first use and again if it dies; each
// guild's RustConn talks to it through here.
type Process struct {
	bin    string
	logger *slog.Logger

	mu    sync.Mutex
	cmd   *exec.Cmd
	stdin io.WriteCloser
	conns map[uint64]*RustConn
	// writeMu keeps one message whole on the pipe.
	writeMu sync.Mutex
	nextID  atomic.Uint64
}

// NewProcess runs bin ("musoak-voice" from PATH when empty) when first needed.
func NewProcess(bin string, logger *slog.Logger) *Process {
	if bin == "" {
		bin = "musoak-voice"
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Process{bin: bin, logger: logger, conns: map[uint64]*RustConn{}}
}

// start runs the program if it is not running. Called with p.mu held.
func (p *Process) start() error {
	if p.cmd != nil {
		return nil
	}
	cmd := exec.Command(p.bin)
	// Its log goes where the bot's does.
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: %v", ErrVoiceProcess, err)
	}
	p.cmd, p.stdin = cmd, stdin
	p.logger.Info("voice: started the voice process", "pid", cmd.Process.Pid)
	go p.read(cmd, stdout)
	return nil
}

// read hands each event to its connection until the program exits, then
// tells every connection theirs is gone.
func (p *Process) read(cmd *exec.Cmd, stdout io.Reader) {
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		var event voiceEvent
		if err := json.Unmarshal(lines.Bytes(), &event); err != nil {
			p.logger.Warn("voice: unreadable line from the voice process", "error", err)
			continue
		}
		guild, err := strconv.ParseUint(event.Guild, 10, 64)
		if err != nil {
			continue
		}
		p.mu.Lock()
		conn := p.conns[guild]
		p.mu.Unlock()
		if conn != nil {
			conn.event(event)
		}
	}
	err := cmd.Wait()
	p.mu.Lock()
	if p.cmd == cmd {
		p.cmd, p.stdin = nil, nil
	}
	conns := make([]*RustConn, 0, len(p.conns))
	for _, conn := range p.conns {
		conns = append(conns, conn)
	}
	p.mu.Unlock()
	p.logger.Warn("voice: the voice process exited", "error", err)
	for _, conn := range conns {
		conn.processGone()
	}
}

// send writes one message, starting the program first if need be.
func (p *Process) send(kind byte, guild uint64, payload []byte) error {
	p.mu.Lock()
	if err := p.start(); err != nil {
		p.mu.Unlock()
		return err
	}
	stdin := p.stdin
	p.mu.Unlock()

	message := make([]byte, 4+9+len(payload))
	binary.BigEndian.PutUint32(message, uint32(9+len(payload)))
	message[4] = kind
	binary.BigEndian.PutUint64(message[5:], guild)
	copy(message[13:], payload)
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := stdin.Write(message); err != nil {
		return fmt.Errorf("%w: %v", ErrVoiceProcess, err)
	}
	return nil
}

func (p *Process) register(guild uint64, conn *RustConn) {
	p.mu.Lock()
	p.conns[guild] = conn
	p.mu.Unlock()
}

func (p *Process) unregister(guild uint64, conn *RustConn) {
	p.mu.Lock()
	if p.conns[guild] == conn {
		delete(p.conns, guild)
	}
	p.mu.Unlock()
}

// Close ends the program: with its stdin closed it hangs up every call and
// exits.
func (p *Process) Close() {
	p.mu.Lock()
	stdin := p.stdin
	p.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
}
