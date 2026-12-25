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
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/pierre-emmanuelJ/iptv-proxy/pkg/xtream"
)

// Providers give their guide twice: whole (xmltv.php), and channel by
// channel in their API (get_simple_data_table), which players ask for the
// channel on screen. At some, the whole guide stops at the end of the day or
// has nothing for most channels, when the API has a week for them. A media
// server only reads the whole guide: the tuner completes it from the API.

const (
	// guideAhead is how far a channel's programmes go in a guide that is
	// not completed.
	guideAhead = 24 * time.Hour
	// maxChannelGuides bounds the channels asked for one guide: a media
	// server is not made for more, and each is a request to the provider.
	maxChannelGuides = 500
	// channelGuideWorkers is how many are asked at once.
	channelGuideWorkers = 4
	// maxChannelGuideFailures is how many failures it takes to stop asking.
	maxChannelGuideFailures = 5
	// maxChannelGuideBytes bounds one answer.
	maxChannelGuideBytes = 16 << 20
)

var (
	// channelGuideFresh is how long an answer is used without asking again:
	// longer than a media server takes to read the guide (Plex reads it
	// several times in a row), shorter than the time between two of its
	// refreshes, which are to bring the provider's latest changes.
	channelGuideFresh = 45 * time.Minute
	// channelGuideTimeout is how long an answer may take.
	channelGuideTimeout = 20 * time.Second
	// channelGuideBudget is how long after the tuner's guide is asked for
	// the API may still be asked: Plex gives up on a guide that is not
	// complete after two minutes, and keeps its old one. Later, the last
	// answers do.
	channelGuideBudget = 90 * time.Second
	// channelGuideLeast is how long the API may be asked in any case once
	// the provider's guide is read, however long that took.
	channelGuideLeast = 20 * time.Second
)

// programme is a programme of a channel, as the API tells it.
type programme struct {
	start, stop              time.Time
	title, description, lang string
}

// channelGuides are the programmes the API gave, by tuner number.
type channelGuides struct {
	mu       sync.Mutex
	byNumber map[string]channelGuide
	// lacking are the channels the last guide lacked programmes for.
	lacking map[string]bool
}

type channelGuide struct {
	programmes []programme
	at         time.Time
}

func (g *channelGuides) get(number string) (channelGuide, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	kept, ok := g.byNumber[number]
	return kept, ok
}

// put keeps an answer, and forgets those too old to be of use.
func (g *channelGuides) put(number string, programmes []programme) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byNumber == nil {
		g.byNumber = map[string]channelGuide{}
	}
	for k, kept := range g.byNumber {
		if time.Since(kept.at) > 24*time.Hour {
			delete(g.byNumber, k)
		}
	}
	g.byNumber[number] = channelGuide{programmes: programmes, at: time.Now()}
}

func (g *channelGuides) setLacking(channels []tunerChannel) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lacking = make(map[string]bool, len(channels))
	for _, ch := range channels {
		g.lacking[ch.Number] = true
	}
}

// among are those of channels that the last guide lacked programmes for.
func (g *channelGuides) among(channels []tunerChannel) []tunerChannel {
	g.mu.Lock()
	defer g.mu.Unlock()
	var found []tunerChannel
	for _, ch := range channels {
		if g.lacking[ch.Number] {
			found = append(found, ch)
		}
	}
	return found
}

// guideFiller completes one guide from the provider's API.
type guideFiller struct {
	c       *Config
	ctx     context.Context
	header  http.Header
	started time.Time
	// early is closed once the channels asked ahead have their answers.
	early chan struct{}

	mu       sync.Mutex
	failures int
	last     error
	late     int // channels there was no time to ask for
}

func (c *Config) newGuideFiller(ctx *gin.Context) *guideFiller {
	f := &guideFiller{c: c, ctx: ctx.Request.Context(), header: c.upstreamHeader(ctx, false), started: time.Now(), early: make(chan struct{})}
	close(f.early) // nothing asked ahead
	return f
}

// askAhead asks for the channels the last guide lacked programmes for, which
// this one most likely lacks too, while the provider's guide is being read:
// that alone can take half a minute.
func (f *guideFiller) askAhead(channels []tunerChannel) {
	channels = f.c.channelGuides.among(channels)
	if len(channels) == 0 {
		return
	}
	f.early = make(chan struct{})
	go func() {
		defer close(f.early)
		f.ask(channels, f.started.Add(channelGuideBudget), func(int, []programme) {})
	}()
}

// ask gives the programmes of each channel, a few channels at a time, and
// returns once all are given. After the deadline, or too many failures, they
// are the last known ones.
func (f *guideFiller) ask(channels []tunerChannel, deadline time.Time, give func(i int, programmes []programme)) {
	asking, stop := context.WithDeadline(f.ctx, deadline)
	defer stop()
	next := make(chan int, len(channels))
	for i := range channels {
		next <- i
	}
	close(next)
	var workers sync.WaitGroup
	for range channelGuideWorkers {
		workers.Go(func() {
			for i := range next {
				f.mu.Lock()
				ask := f.failures < maxChannelGuideFailures
				f.mu.Unlock()
				programmes, err := f.c.channelProgrammes(asking, f.header, channels[i].Number, ask)
				if err != nil {
					f.mu.Lock()
					if asking.Err() != nil {
						f.late++ // not the provider's failure
					} else {
						f.failures++
						f.last = err
					}
					f.mu.Unlock()
				}
				give(i, programmes)
			}
		})
	}
	workers.Wait()
}

// fill writes the programmes the guide lacks for the tuner's channels: those
// that follow its own, which end at ends, for the channels it has less than
// guideAhead of. A channel that is not listed in the guide yet is added to
// it. The provider failing to give them is no error: the guide goes without.
func (f *guideFiller) fill(w io.Writer, channels []tunerChannel, listed map[string]bool, ends map[string]time.Time) error {
	now := time.Now()
	<-f.early // it has a deadline
	var short []tunerChannel
	for _, ch := range channels {
		if ch.GuideID != "" && ends[ch.Number].Before(now.Add(guideAhead)) {
			short = append(short, ch)
		}
	}
	if len(short) > maxChannelGuides {
		log.Printf("[iptv-proxy] tuner guide: %d channels lack programmes, completing the first %d", len(short), maxChannelGuides)
		short = short[:maxChannelGuides]
	}
	f.c.channelGuides.setLacking(short)
	if len(short) == 0 {
		return nil
	}

	deadline := f.started.Add(channelGuideBudget)
	if least := now.Add(channelGuideLeast); least.After(deadline) {
		deadline = least
	}
	f.mu.Lock()
	f.late = 0 // those asked ahead are asked again below
	f.mu.Unlock()

	// Asked a few at a time, written in the order of the list.
	answers := make([]chan []programme, len(short))
	for i := range answers {
		answers[i] = make(chan []programme, 1)
	}
	asked := make(chan struct{})
	ctx, stop := context.WithCancel(f.ctx)
	f.ctx = ctx
	go func() {
		defer close(asked)
		f.ask(short, deadline, func(i int, programmes []programme) { answers[i] <- programmes })
	}()
	defer func() {
		stop()
		<-asked
	}()

	completed := 0
	for i, ch := range short {
		var out bytes.Buffer
		for _, p := range <-answers[i] {
			if p.stop.After(now) && !p.start.Before(ends[ch.Number]) {
				writeProgramme(&out, ch.Number, p)
			}
		}
		if out.Len() == 0 {
			continue
		}
		completed++
		if !listed[ch.Number] {
			if err := writeChannel(w, ch); err != nil {
				return err
			}
		}
		if _, err := w.Write(out.Bytes()); err != nil {
			return err // the client left
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	log.Printf("[iptv-proxy] tuner guide: %d channels had less than a day of programmes, %d completed from the provider's API", len(short), completed)
	if f.late > 0 {
		log.Printf("[iptv-proxy] tuner guide: no time left to ask the provider's API about %d channels, which got its last answers, if any", f.late)
	}
	if f.failures > 0 {
		log.Printf("[iptv-proxy] tuner guide: the provider's API failed %d times, last with: %v", f.failures, f.last)
	}
	return nil
}

// channelProgrammes are a channel's programmes according to the provider's
// API, the last ones it gave when they are recent, when it fails, or when it
// is not to be asked.
func (c *Config) channelProgrammes(ctx context.Context, header http.Header, number string, ask bool) ([]programme, error) {
	kept, ok := c.channelGuides.get(number)
	if !ask || ok && time.Since(kept.at) < channelGuideFresh {
		return kept.programmes, nil
	}
	if err := ctx.Err(); err != nil {
		return kept.programmes, err // out of time
	}
	programmes, err := c.askProgrammes(ctx, header, number)
	if err != nil {
		return kept.programmes, err
	}
	c.channelGuides.put(number, programmes)
	return programmes, nil
}

func (c *Config) askProgrammes(ctx context.Context, header http.Header, number string) ([]programme, error) {
	account, id := c.providerAccount(), number
	if c.merged() {
		var src *source
		src, id = c.sourceOf(number)
		account = src.account
	}
	ctx, cancel := context.WithTimeout(ctx, channelGuideTimeout)
	defer cancel()
	resp, err := c.upstreamDo(ctx, c.apiClient, account.APIURL("player_api.php", url.Values{"action": {"get_simple_data_table"}, "stream_id": {id}}), header)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() // nolint: errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChannelGuideBytes))
	if err != nil {
		return nil, withoutURL(err)
	}
	return decodeProgrammes(body)
}

// errNotProgrammes does not repeat the answer, which may name the
// provider's credentials.
var errNotProgrammes = errors.New("an answer that is not a channel's programmes")

// decodeProgrammes reads the answer of get_simple_data_table: the
// programmes to come, in order. Those without their times are left out.
func decodeProgrammes(body []byte) ([]programme, error) {
	if bytes.Equal(bytes.TrimSpace(body), []byte("[]")) {
		return nil, nil // nothing for that channel
	}
	var answer struct {
		Listings json.RawMessage `json:"epg_listings"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Listings == nil {
		return nil, errNotProgrammes
	}
	listings, err := xtream.DecodeList(answer.Listings)
	if err != nil {
		return nil, errNotProgrammes
	}

	now := time.Now()
	programmes := make([]programme, 0, len(listings))
	for _, entry := range listings {
		start, err := strconv.ParseInt(xtream.Text(entry["start_timestamp"]), 10, 64)
		if err != nil {
			continue
		}
		stop, err := strconv.ParseInt(xtream.Text(entry["stop_timestamp"]), 10, 64)
		if err != nil || stop <= start || !time.Unix(stop, 0).After(now) {
			continue
		}
		programmes = append(programmes, programme{
			start:       time.Unix(start, 0).UTC(),
			stop:        time.Unix(stop, 0).UTC(),
			title:       plainText(xtream.Text(entry["title"])),
			description: plainText(xtream.Text(entry["description"])),
			lang:        xtream.Text(entry["lang"]),
		})
	}
	sort.SliceStable(programmes, func(i, j int) bool { return programmes[i].start.Before(programmes[j].start) })
	// The same programme may be listed more than once.
	once := programmes[:0]
	for _, p := range programmes {
		if len(once) == 0 || p.start.After(once[len(once)-1].start) {
			once = append(once, p)
		}
	}
	return once, nil
}

// plainText decodes a title or description: in base64, but at some providers
// as it is.
func plainText(s string) string {
	if decoded, err := base64.StdEncoding.DecodeString(s); err == nil && utf8.Valid(decoded) {
		return string(decoded)
	}
	return s
}

// writeChannel writes a channel as the tuner's guide gives them: its name
// first, then its number.
func writeChannel(w io.Writer, ch tunerChannel) error {
	number := html.EscapeString(ch.Number)
	_, err := io.WriteString(w, `<channel id="`+number+`"><display-name>`+html.EscapeString(ch.Name)+"</display-name><display-name>"+number+"</display-name></channel>\n")
	return err
}

// writeProgramme writes a programme as XMLTV.
func writeProgramme(out *bytes.Buffer, channel string, p programme) {
	const layout = "20060102150405 -0700"
	escape := func(s string) { _ = xml.EscapeText(out, []byte(s)) } // a bytes.Buffer does not fail
	text := func(element, s string) {
		out.WriteString("<" + element)
		if p.lang != "" {
			out.WriteString(` lang="`)
			escape(p.lang)
			out.WriteString(`"`)
		}
		out.WriteString(">")
		escape(s)
		out.WriteString("</" + element + ">")
	}
	out.WriteString(`<programme start="` + p.start.Format(layout) + `" stop="` + p.stop.Format(layout) + `" channel="`)
	escape(channel)
	out.WriteString(`">`)
	text("title", p.title)
	if p.description != "" {
		text("desc", p.description)
	}
	out.WriteString("</programme>\n")
}
