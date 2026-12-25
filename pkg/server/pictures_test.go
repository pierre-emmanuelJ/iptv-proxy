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
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pierre-emmanuelJ/iptv-proxy/pkg/config"
)

// tsClock is a packet that carries the stream's clock.
func tsClock(at time.Duration) []byte {
	p := bytes.Repeat([]byte{0xff}, tsPacket)
	ticks := int64(at * 90000 / time.Second)
	copy(p, []byte{tsSync, 0x01, 0x00, 0x20, 183, 0x10,
		byte(ticks >> 25), byte(ticks >> 17), byte(ticks >> 9), byte(ticks >> 1), byte(ticks << 7), 0})
	return p
}

// tsPicture is a packet in which a picture starts with the given NAL unit.
func tsPicture(streamID, nal byte) []byte {
	p := bytes.Repeat([]byte{0xff}, tsPacket)
	copy(p, []byte{tsSync, 0x41, 0x00, 0x10,
		0, 0, 1, streamID, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1,
		0, 0, 0, 1, 9, 0xf0, // access unit delimiter
		0, 0, 0, 1, nal})
	return p
}

// tsVideo is a stream from one time to another, a picture each 100 ms and a
// full one each time every passes.
func tsVideo(from, to, every time.Duration) []byte {
	var b []byte
	for at := from; at < to; at += 100 * time.Millisecond {
		nal := byte(0x41)
		if at%every == 0 {
			nal = 0x67
		}
		b = append(append(b, tsClock(at)...), tsPicture(0xe0, nal)...)
	}
	return b
}

// lastClock is the last clock value in what was sent.
func lastClock(b []byte) time.Duration {
	var last time.Duration
	for i := 0; i+tsPacket <= len(b); i += tsPacket {
		if at, ok := packetClock(b[i : i+tsPacket]); ok {
			last = at
		}
	}
	return last
}

func TestPictureWriterEndsAfterAFullPicture(t *testing.T) {
	const second = time.Second
	// what the provider sent so far, and where what the client has must end
	for _, tc := range []struct{ sent, every, end time.Duration }{
		{5 * second, 10 * second, second},
		{20 * second, 10 * second, 11 * second},
		{21 * second, 10 * second, 20900 * time.Millisecond},
		{25 * second, 10 * second, 21 * second},
		{29 * second, 10 * second, 21 * second},
		{29500 * time.Millisecond, 2 * second, 29 * second},
		{25 * second, second, 24900 * time.Millisecond},
	} {
		var got bytes.Buffer
		now := time.Unix(0, 0)
		w := newPictureWriter(&got)
		w.now = func() time.Time { return now }

		all := tsVideo(0, tc.sent, tc.every)
		for rest := all; len(rest) > 0; { // in chunks that cut anywhere between packets
			n := min(7*tsPacket, len(rest))
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if end := lastClock(got.Bytes()); end != tc.end {
			t.Errorf("%s sent, a full picture every %s: the client has %s, want %s", tc.sent, tc.every, end, tc.end)
		}

		// past the first seconds nothing is held any more, and nothing was lost
		now = now.Add(pictureHold + second)
		more := tsVideo(tc.sent, tc.sent+second, tc.every)
		if _, err := w.Write(more); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), append(all, more...)) {
			t.Errorf("%s sent, a full picture every %s: the stream is not whole", tc.sent, tc.every)
		}
	}
}

func TestPictureWriterLetsThrough(t *testing.T) {
	reset := append(tsVideo(100*time.Second, 105*time.Second, 10*time.Second), tsVideo(0, 500*time.Millisecond, 10*time.Second)...)
	for name, stream := range map[string][]byte{
		"no full picture":     tsVideo(time.Second, 9*time.Second, 10*time.Second),
		"not MPEG-TS":         bytes.Repeat([]byte("x"), 10*tsPacket),
		"not whole packets":   tsVideo(0, 9*time.Second, 10*time.Second)[:5*tsPacket+10],
		"a clock that resets": reset,
	} {
		var got bytes.Buffer
		w := newPictureWriter(&got)
		if n, err := w.Write(stream); err != nil || n != len(stream) {
			t.Fatalf("%s: wrote %d of %d, %v", name, n, len(stream), err)
		}
		if !bytes.Equal(got.Bytes(), stream) {
			t.Errorf("%s: %d bytes of %d went through", name, got.Len(), len(stream))
		}
	}
	if n, err := newPictureWriter(io.Discard).Write(nil); n != 0 || err != nil {
		t.Errorf("an empty write: %d, %v", n, err)
	}
}

func TestPictureWriterHoldsALimitedAmount(t *testing.T) {
	var got bytes.Buffer
	w := newPictureWriter(&got)
	start := tsVideo(0, 2*time.Second, 10*time.Second)
	filler := bytes.Repeat(tsPicture(0xe0, 0x41), 10000)
	sent := len(start)
	if _, err := w.Write(start); err != nil {
		t.Fatal(err)
	}
	for sent <= pictureBacklog+len(start) {
		if _, err := w.Write(filler); err != nil {
			t.Fatal(err)
		}
		sent += len(filler)
	}
	if got.Len() != sent {
		t.Errorf("%d bytes of %d went through", got.Len(), sent)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("the client left") }

func TestPictureWriterReportsAClientThatLeft(t *testing.T) {
	w := newPictureWriter(brokenWriter{})
	if _, err := w.Write(tsVideo(0, time.Second, 10*time.Second)); err == nil {
		t.Error("no error")
	}
	w = newPictureWriter(brokenWriter{})
	w.held = tsClock(0)
	if _, err := w.Write(tsVideo(0, time.Second, 10*time.Second)); err == nil {
		t.Error("no error with packets held")
	}
	w.done = true
	if _, err := w.Write(tsClock(0)); err == nil {
		t.Error("no error once nothing is held any more")
	}
}

func TestStartsFullPicture(t *testing.T) {
	access := tsPicture(0xe0, 0x41)
	copy(access[3:], []byte{0x30, 1, 0x40, 0, 0, 1, 0xe0, 0, 0, 0x80, 0x80, 5})
	audio := bytes.Clone(access)
	audio[9] = 0xc0
	next := tsPicture(0xe0, 0x67)
	next[1] = 0x01
	full := tsPicture(0xe0, 0x67)
	full[3], full[4] = 0x30, 183
	for name, tc := range map[string]struct {
		packet []byte
		want   bool
	}{
		"H.264":                       {tsPicture(0xe0, 0x67), true},
		"H.264, another importance":   {tsPicture(0xe1, 0x27), true},
		"H.265":                       {tsPicture(0xe0, 0x40), true},
		"MPEG-2":                      {tsPicture(0xe0, 0xb3), true},
		"marked as an entry point":    {access, true},
		"a picture that needs others": {tsPicture(0xe0, 0x41), false},
		"sound marked the same way":   {audio, false},
		"sound":                       {tsPicture(0xc0, 0x67), false},
		"the middle of a picture":     {next, false},
		"no room for a picture":       {full, false},
		"a clock":                     {tsClock(time.Second), false},
	} {
		if got := startsFullPicture(tc.packet); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The tuner sends a stream by full pictures, and all of it when the provider
// ends it early.
func TestTunerStreamEndsAfterAFullPicture(t *testing.T) {
	retries := streamRetries
	streamRetries = []time.Duration{0}
	t.Cleanup(func() { streamRetries = retries })

	stream := tsVideo(0, 15*time.Second, 10*time.Second)
	end := make(chan struct{})
	var asked atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) > 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(stream)
		w.(http.Flusher).Flush()
		<-end
	}))
	defer provider.Close()
	list := t.TempDir() + "/list.m3u"
	if err := os.WriteFile(list, []byte("#EXTM3U\n#EXTINF:-1,One\n"+provider.URL+"/one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tuner := tunerOf(t, newProvider(t), func(c *config.ProxyConfig) {
		c.RemoteURL, _ = url.Parse(list)
		c.XtreamBaseURL, c.XtreamUser, c.XtreamPassword = "", "", ""
	})

	resp, err := http.Get(lineupOf(t, tuner)[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() // nolint: errcheck
	reads := make(chan []byte)
	go func() {
		defer close(reads)
		for {
			b := make([]byte, 1<<20)
			n, err := resp.Body.Read(b)
			reads <- b[:n]
			if err != nil {
				return
			}
		}
	}()
	var got []byte
	for quiet := false; !quiet; {
		select {
		case b := <-reads:
			got = append(got, b...)
		case <-time.After(300 * time.Millisecond):
			quiet = true
		}
	}
	if at := lastClock(got); at != 11*time.Second {
		t.Errorf("the client has %s of the stream, want 11s", at)
	}
	close(end)
	for b := range reads {
		got = append(got, b...)
	}
	if !bytes.Equal(got, stream) {
		t.Errorf("the client got %d bytes, the provider sent %d", len(got), len(stream))
	}
}
