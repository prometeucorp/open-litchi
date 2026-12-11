package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/yamux"
)

const maxStreamHeaderBytes = 8 * 1024

// YamuxConfig returns tuned defaults for Server<->Node and Node<->VM tunnels.
func YamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 15 * time.Second
	cfg.MaxStreamWindowSize = 1024 * 1024 // 1 MiB for smooth VNC / PTY throughput
	cfg.LogOutput = io.Discard
	return cfg
}

// WriteStreamHeader writes a single newline-terminated JSON StreamHeader.
func WriteStreamHeader(w io.Writer, hdr StreamHeader) error {
	b, err := json.Marshal(hdr)
	if err != nil {
		return err
	}
	if len(b)+1 > maxStreamHeaderBytes {
		return fmt.Errorf("stream header exceeds %d bytes", maxStreamHeaderBytes)
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// ReadStreamHeader reads a newline-terminated JSON StreamHeader byte-by-byte
// so zero subsequent raw stream bytes are ever over-read or lost.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var buf []byte
	one := make([]byte, 1)
	for {
		n, err := r.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			buf = append(buf, one[0])
			if len(buf) > maxStreamHeaderBytes {
				return StreamHeader{}, errors.New("stream header too large")
			}
		}
		if err != nil {
			return StreamHeader{}, err
		}
	}
	var hdr StreamHeader
	if err := json.Unmarshal(buf, &hdr); err != nil {
		return StreamHeader{}, fmt.Errorf("invalid stream header: %w", err)
	}
	return hdr, nil
}
