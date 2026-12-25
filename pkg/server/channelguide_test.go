package server

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pierre-emmanuelJ/iptv-proxy/pkg/config"
)

// listing is an entry of get_simple_data_table, from and to hours from now.
func listing(title string, from, to int) string {
	now := time.Now().Truncate(time.Hour)
	at := func(hours int) int64 { return now.Add(time.Duration(hours) * time.Hour).Unix() }
	return fmt.Sprintf(`{"title":%q,"description":"","lang":"fr","start_timestamp":"%d","stop_timestamp":%d}`,
		base64.StdEncoding.EncodeToString([]byte(title)), at(from), at(to))
}

func table(listings ...string) string {
	return `{"epg_listings":[` + strings.Join(listings, ",") + `]}`
}

// guideOf is a guide with a programme ending hours from now for each channel.
func guideOf(hours int, channels ...string) string {
	stop := time.Now().Truncate(time.Hour).Add(time.Duration(hours) * time.Hour).UTC().Format("20060102150405 -0700")
	var b strings.Builder
	b.WriteString("<tv>\n")
	for _, ch := range channels {
		fmt.Fprintf(&b, "<channel id=%q><display-name>%s</display-name></channel>\n", ch, ch)
	}
	for _, ch := range channels {
		fmt.Fprintf(&b, "<programme stop=%q channel=%q><title>From the guide</title></programme>\n", stop, ch)
	}
	return b.String() + "</tv>\n"
}

// asked records the streams whose table was asked.
type asked struct {
	mu      sync.Mutex
	streams map[string]int
}

func (a *asked) of(answer func(stream string) (int, string)) func(string) (int, string) {
	a.streams = map[string]int{}
	return func(stream string) (int, string) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.streams[stream]++
		return answer(stream)
	}
}

func (a *asked) String() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return fmt.Sprint(a.streams)
}

func guideFrom(t *testing.T, tuner string) string {
	t.Helper()
	resp, guide := get(t, tuner+"/guide.xml")
	if resp.StatusCode != http.StatusOK || !strings.HasSuffix(guide, "</tv>\n") {
		t.Fatalf("status %d, guide:\n%s", resp.StatusCode, guide)
	}
	noCredentials(t, "guide", guide)
	return guide
}

// A channel the guide says little about gets what follows from the API, and
// one it does not have is added.
func TestTunerGuideCompleted(t *testing.T) {
	logs := captureLogs(t)
	p := newProvider(t)
	p.ownGuide = guideOf(2, "one.fr")
	p.moreStreams = `,{"name":"Extra & co","stream_id":6,"category_id":"10","epg_channel_id":"extra.fr"}` +
		`,{"name":"Nothing","stream_id":7,"category_id":"10","epg_channel_id":"nothing.fr"}`
	var calls asked
	p.table = calls.of(func(stream string) (int, string) {
		switch stream {
		case "1": // out of order, one twice, one the guide has
			return http.StatusOK, table(listing("Second", 3, 30), listing("In the guide", 1, 2), listing("First <&>", 2, 3), listing("Second", 3, 30))
		case "6":
			return http.StatusOK, table(listing("Over", -3, -2), listing("Now", -1, 1))
		default:
			return http.StatusOK, `[]`
		}
	})
	tuner := tunerOf(t, p, nil)

	guide := guideFrom(t, tuner)
	at := func(hours int) string {
		return time.Now().Truncate(time.Hour).Add(time.Duration(hours) * time.Hour).UTC().Format("20060102150405 -0700")
	}
	want := `<tv>
<channel id="1"><display-name>one.fr</display-name><display-name>1</display-name></channel>
<programme stop="` + at(2) + `" channel="1"><title>From the guide</title></programme>
<programme start="` + at(2) + `" stop="` + at(3) + `" channel="1"><title lang="fr">First &lt;&amp;&gt;</title></programme>
<programme start="` + at(3) + `" stop="` + at(30) + `" channel="1"><title lang="fr">Second</title></programme>
<channel id="6"><display-name>Extra &amp; co</display-name><display-name>6</display-name></channel>
<programme start="` + at(-1) + `" stop="` + at(1) + `" channel="6"><title lang="fr">Now</title></programme>
</tv>
`
	if guide != want {
		t.Errorf("guide:\n%s\nwant:\n%s", guide, want)
	}
	// channel 2 and 3 have no guide id: nothing to ask
	if calls.String() != "map[1:1 6:1 7:1]" {
		t.Errorf("asked: %v", calls.String())
	}
	if !strings.Contains(logs.String(), "3 channels had less than a day of programmes, 2 completed") {
		t.Errorf("logs:\n%s", logs.String())
	}

	// asked again soon after, the provider's API is left alone
	if again := guideFrom(t, tuner); again != want || calls.String() != "map[1:1 6:1 7:1]" {
		t.Errorf("again, asked %v:\n%s", calls.String(), again)
	}

	// the provider's guide failing, the kept one is the completed one
	p.down.Store(true)
	if kept := guideFrom(t, tuner); kept != want {
		t.Errorf("kept guide:\n%s", kept)
	}
	noProviderCredentials(t, "logs", logs.String())
}

// A guide that goes far enough costs the provider no request.
func TestTunerGuideLongEnough(t *testing.T) {
	p := newProvider(t)
	p.ownGuide = guideOf(26, "one.fr")
	var calls asked
	p.table = calls.of(func(string) (int, string) { return http.StatusOK, table(listing("More", 26, 28)) })
	if guide := guideFrom(t, tunerOf(t, p, nil)); strings.Contains(guide, "More") || calls.String() != "map[]" {
		t.Errorf("asked %v:\n%s", calls.String(), guide)
	}
}

// Providers do not always write a guide id the same way in the list and in
// the guide.
func TestTunerGuideOtherCase(t *testing.T) {
	p := newProvider(t)
	p.ownGuide = guideOf(48, "One.FR", "extra.fr", "EXTRA.fr")
	p.moreStreams = `,{"name":"Extra","stream_id":6,"category_id":"10","epg_channel_id":"extra.fr"}`
	guide := guideFrom(t, tunerOf(t, p, nil))
	for _, n := range []string{"1", "6"} {
		if strings.Count(guide, `<channel id="`+n+`">`) != 1 || strings.Count(guide, ` channel="`+n+`">`) != 1 {
			t.Errorf("channel %s:\n%s", n, guide)
		}
	}

	// so do playlists; they have no API to complete the guide from
	file := t.TempDir() + "/list.m3u"
	list := "#EXTM3U url-tvg=\"" + p.URL + "/epg.xml\"\n#EXTINF:-1 tvg-id=\"one.fr\",One\n" + p.URL + "/stream/a.ts\n"
	if err := os.WriteFile(file, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	p.ownGuide = guideOf(2, "One.FR")
	guide = guideFrom(t, tunerOf(t, p, func(c *config.ProxyConfig) {
		c.XtreamBaseURL, c.XtreamUser, c.XtreamPassword = "", "", ""
		c.RemoteURL, _ = url.Parse(file)
	}))
	if strings.Count(guide, ` channel="1">`) != 1 {
		t.Errorf("playlist:\n%s", guide)
	}
}

// An API that fails takes nothing from the guide, and is not insisted on.
func TestTunerGuideAPIDown(t *testing.T) {
	logs := captureLogs(t)
	fresh := channelGuideFresh
	channelGuideFresh = 0
	t.Cleanup(func() { channelGuideFresh = fresh })

	p := newProvider(t)
	p.ownGuide = guideOf(2, "one.fr")
	for i := 10; i < 60; i++ {
		p.moreStreams += `,{"name":"C","stream_id":` + strconv.Itoa(i) + `,"category_id":"10","epg_channel_id":"c` + strconv.Itoa(i) + `.fr"}`
	}
	var mu sync.Mutex
	down := false
	var calls asked
	p.table = calls.of(func(stream string) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return http.StatusForbidden, "<html>xuser/xpass</html>"
		}
		return http.StatusOK, table(listing("Later "+stream, 3, 4))
	})
	tuner := tunerOf(t, p, nil)
	full := guideFrom(t, tuner)
	if n := strings.Count(full, "Later "); n != 51 {
		t.Fatalf("%d channels completed:\n%s", n, full)
	}

	mu.Lock()
	down = true
	mu.Unlock()
	before := p.count("/player_api.php")
	if guide := guideFrom(t, tuner); guide != full {
		t.Errorf("what the API gave before is not used:\n%s", guide)
	}
	// the list of channels, then failures: as many as allowed, and those
	// under way when the last one came
	if n := p.count("/player_api.php") - before; n < 1+maxChannelGuideFailures || n > 1+maxChannelGuideFailures+channelGuideWorkers {
		t.Errorf("%d requests to a failing API", n)
	}
	if !strings.Contains(logs.String(), "last with: HTTP 403") {
		t.Errorf("logs:\n%s", logs.String())
	}
	noProviderCredentials(t, "logs", logs.String())
}

// With several sources, each is asked for its own channels, under its ids.
func TestTunerGuideOfSources(t *testing.T) {
	p, q := newProvider(t), newProvider(t)
	p.ownGuide = guideOf(48, "one.fr")
	q.moreStreams = `,{"name":"Extra","stream_id":6,"category_id":"10","epg_channel_id":"extra.fr"}`
	var first, second asked
	p.table = first.of(func(string) (int, string) { return http.StatusOK, table() })
	q.table = second.of(func(string) (int, string) { return http.StatusOK, table(listing("From the second", 1, 2)) })
	guide := guideFrom(t, tunerOf(t, p, withSource(q)))
	if !strings.Contains(guide, `channel="100000006"><title lang="fr">From the second</title>`) || first.String() != "map[]" || second.String() != "map[6:1]" {
		t.Errorf("asked %v and %v, guide:\n%s", first.String(), second.String(), guide)
	}
}

func TestDecodeProgrammes(t *testing.T) {
	later := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	end := strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10)
	times := `"start_timestamp":` + later + `,"stop_timestamp":"` + end + `"`
	for body, want := range map[string]string{
		`{"epg_listings":[{"title":"bm90ZQ==","description":"w6k=",` + times + `}]}`:                           "note|é",
		`{"epg_listings":{"0":{"title":"not base64 !!",` + times + `}}}`:                                       "not base64 !!|",
		`{"epg_listings":[{"title":"News",` + times + `}]}`:                                                    "News|", // valid base64 of no text
		`{"epg_listings":[{"title":"bm90ZQ==","start":"2026-01-01 00:00:00"}]}`:                                "",
		`{"epg_listings":[{"title":"bm90ZQ==","start_timestamp":` + end + `,"stop_timestamp":` + later + `}]}`: "",
		`{"epg_listings":[{"title":"bm90ZQ==","start_timestamp":` + later + `}]}`:                              "",
		`{"epg_listings":null}`:  "",
		` [] `:                   "",
		`{"user_info":{}}`:       "error",
		`{"epg_listings":false}`: "", // as xtream.DecodeList takes it
		`<html>`:                 "error",
	} {
		programmes, err := decodeProgrammes([]byte(body))
		got := ""
		if err != nil {
			got = "error"
		}
		for _, p := range programmes {
			got += p.title + "|" + p.description
		}
		if got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

func TestChannelGuidesForgetOld(t *testing.T) {
	var g channelGuides
	g.put("1", nil)
	g.byNumber["1"] = channelGuide{at: time.Now().Add(-25 * time.Hour)}
	g.put("2", nil)
	if _, ok := g.get("1"); ok {
		t.Error("an answer of yesterday is still kept")
	}
}

// Media servers refresh their guide every hour at most: each refresh gets
// the provider's latest programmes, the downloads of one refresh share them.
func TestTunerGuideRefreshed(t *testing.T) {
	p := newProvider(t)
	var calls asked
	p.table = calls.of(func(string) (int, string) { return http.StatusOK, table(listing("New", 1, 2)) })
	remote, _ := url.Parse("")
	c, err := NewServer(&config.ProxyConfig{
		HostConfig:    &config.HostConfiguration{Hostname: "proxy.example", Port: 8080},
		XtreamBaseURL: p.URL, XtreamUser: xUser, XtreamPassword: xPass,
		User: user, Password: pass, RemoteURL: remote,
	})
	if err != nil {
		t.Fatal(err)
	}
	for age, want := range map[time.Duration]string{10 * time.Minute: "Kept", 59 * time.Minute: "New"} {
		c.channelGuides.byNumber = map[string]channelGuide{"1": {programmes: []programme{{title: "Kept"}}, at: time.Now().Add(-age)}}
		got, err := c.channelProgrammes(t.Context(), http.Header{}, "1", true)
		if err != nil || len(got) != 1 || got[0].title != want {
			t.Errorf("an answer %s old: %v, %v, want %s", age, got, err, want)
		}
	}
}

// The channels the last guide lacked programmes for are asked again while
// the provider's guide is still being read.
func TestTunerGuideAskedAhead(t *testing.T) {
	fresh := channelGuideFresh
	channelGuideFresh = 0
	t.Cleanup(func() { channelGuideFresh = fresh })

	p := newProvider(t)
	p.ownGuide = guideOf(2, "one.fr")
	calls := make(chan string, 100)
	p.table = func(stream string) (int, string) {
		calls <- stream
		return http.StatusOK, table(listing("Later "+stream, 3, 4))
	}
	reads, ahead := 0, false
	p.guideHeld = func() {
		if reads++; reads == 1 {
			return // nothing is known to lack yet
		}
		for len(calls) > 0 {
			<-calls // those of the first guide
		}
		select {
		case <-calls:
			ahead = true
		case <-time.After(5 * time.Second):
		}
	}
	tuner := tunerOf(t, p, nil)
	first := guideFrom(t, tuner)
	if !strings.Contains(first, "Later 1") {
		t.Fatalf("not completed:\n%s", first)
	}
	if second := guideFrom(t, tuner); second != first {
		t.Errorf("another guide the second time:\n%s", second)
	}
	if !ahead {
		t.Error("the API is only asked once the provider's guide is read")
	}
}

// An API too slow to answer in time does not hold the guide: it gets the
// last answers, and the channels never answered go without.
func TestTunerGuideInTime(t *testing.T) {
	logs := captureLogs(t)
	fresh, budget, least := channelGuideFresh, channelGuideBudget, channelGuideLeast
	channelGuideFresh = 0
	t.Cleanup(func() { channelGuideFresh, channelGuideBudget, channelGuideLeast = fresh, budget, least })

	p := newProvider(t)
	p.ownGuide = guideOf(2, "one.fr")
	for i := 10; i < 60; i++ {
		p.moreStreams += `,{"name":"C","stream_id":` + strconv.Itoa(i) + `,"category_id":"10","epg_channel_id":"c` + strconv.Itoa(i) + `.fr"}`
	}
	var slow atomic.Bool
	released := make(chan struct{})
	t.Cleanup(func() { close(released) }) // before the provider closes
	p.table = func(stream string) (int, string) {
		if slow.Load() {
			<-released
		}
		return http.StatusOK, table(listing("Later "+stream, 3, 4))
	}
	tuner := tunerOf(t, p, nil)
	full := guideFrom(t, tuner)

	slow.Store(true)
	channelGuideBudget, channelGuideLeast = 300*time.Millisecond, 200*time.Millisecond
	begin := time.Now()
	if guide := guideFrom(t, tuner); guide != full {
		t.Errorf("the last answers are not used:\n%s", guide)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("the guide took %s", took)
	}
	if got := logs.String(); !strings.Contains(got, "no time left") || strings.Contains(got, "API failed") {
		t.Errorf("logs:\n%s", got)
	}

	// a proxy just started has no last answers
	if guide := guideFrom(t, tunerOf(t, p, nil)); strings.Contains(guide, "Later") || !strings.Contains(guide, "From the guide") {
		t.Errorf("guide without answers:\n%s", guide)
	}
}
