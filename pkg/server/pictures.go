/*
 * Iptv-Proxy is a project to proxyfie an m3u file and to proxyfie an Xtream iptv service (client API).
 * Copyright (C) 2020  Pierre-Emmanuel Jacquier
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package server

import (
	"io"
	"time"
)

const (
	tsPacket = 188
	tsSync   = 0x47

	// pictureHold is how long after its start a stream is held at its full
	// pictures: enough for a media server to begin playing.
	pictureHold = 30 * time.Second
	// pictureMargin is what is sent after a full picture before waiting for
	// the next one.
	pictureMargin = time.Second
	// pictureBacklog bounds what is kept back.
	pictureBacklog = 16 << 20
)

// pictureWriter sends the beginning of a live MPEG-TS stream in steps that
// each end just after a full picture (a keyframe).
//
// Plex records a tuner's stream, and begins playing three seconds before the
// end of what it has. When the next full picture is more than about four
// seconds further it gives up, which happens every other time on a channel
// that sends one every ten seconds. With a recording that always ends just
// after a full picture, that picture is right ahead of where Plex begins,
// however long the player takes.
//
// Nothing is dropped or reordered, and a stream in which no full picture is
// recognised goes through as it comes.
type pictureWriter struct {
	w io.Writer

	now      func() time.Time // time.Now, but for the tests
	deadline time.Time
	done     bool // the stream goes through as it comes from now on

	clock   time.Duration // the stream's own clock
	picture time.Duration // the clock at the last full picture
	seen    bool          // a full picture came
	holding bool
	held    []byte
}

func newPictureWriter(w io.Writer) *pictureWriter {
	return &pictureWriter{w: w, now: time.Now}
}

// Write takes whole packets, as the hub hands them.
func (p *pictureWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if p.deadline.IsZero() {
		p.deadline = p.now().Add(pictureHold)
	}
	if !p.done && (p.now().After(p.deadline) || len(b)%tsPacket != 0 || b[0] != tsSync) {
		p.done = true
	}
	if p.done {
		if err := p.Flush(); err != nil {
			return 0, err
		}
		return p.w.Write(b)
	}

	// b up to ready is sent, the rest is held
	ready := 0
	for i := 0; i < len(b); i += tsPacket {
		packet := b[i : i+tsPacket]
		if at, ok := packetClock(packet); ok {
			p.clock = at
		}
		switch {
		case startsFullPicture(packet):
			p.picture, p.seen, p.holding = p.clock, true, false
		case p.seen && !p.holding:
			// a clock that goes back was reset: the stream begins again
			since := p.clock - p.picture
			p.holding = since > pictureMargin || since < 0
		}
		if !p.holding {
			ready = i + tsPacket
		}
	}

	if ready > 0 {
		if err := p.Flush(); err != nil {
			return 0, err
		}
		if _, err := p.w.Write(b[:ready]); err != nil {
			return 0, err
		}
	}
	p.held = append(p.held, b[ready:]...)
	if len(p.held) > pictureBacklog {
		p.done = true
		return len(b), p.Flush()
	}
	return len(b), nil
}

// Flush sends what is held.
func (p *pictureWriter) Flush() error {
	if len(p.held) == 0 {
		return nil
	}
	_, err := p.w.Write(p.held)
	p.held = nil
	return err
}

// packetClock is the clock reference (PCR) of a packet that has one.
func packetClock(p []byte) (time.Duration, bool) {
	const adaptation, reference = 0x20, 0x10
	if p[3]&adaptation == 0 || p[4] < 7 || p[5]&reference == 0 {
		return 0, false
	}
	ticks := int64(p[6])<<25 | int64(p[7])<<17 | int64(p[8])<<9 | int64(p[9])<<1 | int64(p[10])>>7
	return time.Duration(ticks) * time.Second / 90000, true
}

// startsFullPicture tells whether a video picture that needs no other one
// starts in a packet: the packet says so, or it holds the parameters that
// come before such a picture.
func startsFullPicture(p []byte) bool {
	const start, adaptation, payload, randomAccess = 0x40, 0x20, 0x10, 0x40
	if p[1]&start == 0 || p[3]&payload == 0 {
		return false
	}
	at, access := 4, false
	if p[3]&adaptation != 0 {
		access = p[4] > 0 && p[5]&randomAccess != 0
		at += 1 + int(p[4])
	}
	// 0xE0 to 0xEF are the video streams
	if at+9 > len(p) || p[at] != 0 || p[at+1] != 0 || p[at+2] != 1 || p[at+3]&0xf0 != 0xe0 {
		return false
	}
	if access {
		return true
	}
	for i := at + 9; i+3 < len(p); i++ {
		if p[i] != 0 || p[i+1] != 0 || p[i+2] != 1 {
			continue
		}
		switch p[i+3] {
		case 0x27, 0x47, 0x67, // H.264 sequence parameters
			0x40, // H.265 video parameters
			0xb3: // MPEG-2 sequence header
			return true
		}
	}
	return false
}
