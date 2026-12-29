package engine_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benjamincottle/gymrouter/internal/engine"
	"github.com/benjamincottle/gymrouter/internal/engine/enginetest"
	"github.com/benjamincottle/gymrouter/internal/geo"
	"github.com/benjamincottle/gymrouter/internal/lines"
	"github.com/benjamincottle/gymrouter/internal/raptor"
	"github.com/benjamincottle/gymrouter/internal/tfnsw"
	"github.com/benjamincottle/gymrouter/internal/walk"
	"github.com/benjamincottle/gymrouter/internal/walk/walktest"
)

var ctx = context.Background()

func TestInitLoadsTodayWithoutRealtime(t *testing.T) {
	env := enginetest.New(t, "", nil)
	s, err := env.Engine.SnapshotFor(env.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.Realtime || s.Date.Format("2006-01-02") != "2026-10-03" || len(s.Day.Trips) == 0 {
		t.Fatalf("snapshot: realtime=%v date=%v trips=%d", s.Realtime, s.Date, len(s.Day.Trips))
	}
	if env.Fetcher.Downloads != 0 {
		t.Error("static files exist; nothing should be downloaded")
	}
	if h := env.Engine.Health(); !h.OK || h.ServiceDate != "2026-10-03" {
		t.Errorf("health: %+v", h)
	}
}

func TestPollingOnlyWhileActive(t *testing.T) {
	env := enginetest.New(t, "", nil)
	h := env.Engine.Health()
	if h.PollingActive {
		t.Fatal("should start idle")
	}
	env.Engine.Touch()
	if !env.Engine.Health().PollingActive {
		t.Fatal("Touch should activate polling")
	}
	env.Clock.Advance(11 * time.Minute)
	if env.Engine.Health().PollingActive {
		t.Fatal("polling should stop 10 min after the last request")
	}
}

func TestPollSchedulesAndAppliesRealtime(t *testing.T) {
	env := enginetest.New(t, "", nil)
	feeds := len(tfnsw.FeedsFor(enginetest.Preload)) // trains, metro, buses
	env.Engine.PollOnce(ctx)
	if got := env.Fetcher.CallCount(); got != 2*feeds {
		t.Fatalf("first poll: %d calls, want %d", got, 2*feeds)
	}
	s, err := env.Engine.SnapshotFor(env.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Realtime || s.Stats.Matched == 0 {
		t.Fatalf("realtime not applied: %+v", s.Stats)
	}
	if s.Static == nil || s.Static.Realtime {
		t.Error("realtime snapshot should keep its static base")
	}

	env.Engine.PollOnce(ctx) // nothing due yet
	if got := env.Fetcher.CallCount(); got != 2*feeds {
		t.Fatalf("immediate re-poll made requests: %d", got)
	}
	env.Clock.Advance(16 * time.Second) // vehicles due (15 s), trip updates not (30 s)
	env.Engine.PollOnce(ctx)
	if tu, vp := env.Fetcher.FeedCalls("/realtime/"), env.Fetcher.FeedCalls("/vehiclepos/"); tu != feeds || vp != 2*feeds {
		t.Fatalf("after 16 s: tu=%d vp=%d", tu, vp)
	}
	env.Clock.Advance(15 * time.Second)
	env.Engine.PollOnce(ctx)
	if tu := env.Fetcher.FeedCalls("/realtime/"); tu != 2*feeds {
		t.Fatalf("after 31 s: tu=%d", tu)
	}
	if v := env.Engine.Vehicles(lines.MustSet("metro M1")); len(v) == 0 {
		t.Error("no metro vehicles")
	}
	if h := env.Engine.Health(); h.RequestsToday != 5*feeds || h.RealtimeStats == nil {
		t.Errorf("health: %+v", h)
	}
}

func TestStaleRealtimeFallsBackToTimetable(t *testing.T) {
	env := enginetest.New(t, "", nil)
	env.Engine.PollOnce(ctx)
	env.Clock.Advance(4 * time.Minute)
	s, err := env.Engine.SnapshotFor(env.Clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.Realtime {
		t.Error("4-minute-old predictions should not be used")
	}
	if len(env.Engine.Vehicles(lines.MustSet("metro M1"))) != 0 {
		t.Error("stale vehicles should not be returned")
	}
}

func TestRateLimitBacksOff(t *testing.T) {
	env := enginetest.New(t, "", nil)
	env.Fetcher.Err = tfnsw.ErrLimited
	env.Engine.PollOnce(ctx)
	first := env.Fetcher.CallCount()
	if first != 1 {
		t.Fatalf("should stop after the first rejected request, made %d", first)
	}
	if h := env.Engine.Health(); h.Feeds[0].Error == "" {
		t.Error("health should report the feed error")
	}
	env.Fetcher.Err = nil
	env.Clock.Advance(4 * time.Minute)
	env.Engine.PollOnce(ctx)
	if env.Fetcher.CallCount() != first {
		t.Fatal("polled during backoff")
	}
	env.Clock.Advance(2 * time.Minute)
	env.Engine.PollOnce(ctx)
	if env.Fetcher.CallCount() == first {
		t.Fatal("did not resume after backoff")
	}
}

// poll runs the polling loop's turns for d, as pollLoop would.
func poll(env *enginetest.Env, d time.Duration) {
	for end := env.Clock.Now().Add(d); env.Clock.Now().Before(end); env.Clock.Advance(2 * time.Second) {
		env.Engine.PollOnce(ctx)
	}
}

func TestOneFailingFeedLeavesTheOthersLive(t *testing.T) {
	for _, c := range []struct{ name, failing string }{
		{"trip updates", "/realtime/sydneytrains"},
		{"vehicles", "/vehiclepos/sydneytrains"},
		{"both", "/sydneytrains"},
	} {
		for _, later := range []bool{false, true} { // failing from the start, or after working for a while
			t.Run(fmt.Sprintf("%s later=%v", c.name, later), func(t *testing.T) {
				env := enginetest.New(t, "", nil)
				if later {
					poll(env, time.Minute)
				}
				env.Fetcher.Failing = map[string]error{c.failing: errors.New("HTTP 500")}
				env.Fetcher.Calls = nil
				poll(env, 10*time.Minute)

				s, err := env.Engine.SnapshotFor(env.Clock.Now())
				if err != nil {
					t.Fatal(err)
				}
				if !s.Realtime || env.Clock.Now().Sub(s.RealtimeAt) > 2*time.Minute {
					t.Errorf("the working feeds' predictions are not in use: realtime=%v at %v", s.Realtime, s.RealtimeAt)
				}
				if len(env.Engine.Vehicles(lines.MustSet("metro M1"))) == 0 {
					t.Error("no metro vehicles")
				}
				if n := env.Fetcher.FeedCalls(c.failing); n > 2*22 {
					t.Errorf("the failing feed was asked %d times in 10 minutes", n)
				}
				if h := env.Engine.Health(); h.Feeds[0].Error == "" || h.Feeds[1].Error != "" {
					t.Errorf("health should name the failing feed only: %+v", h.Feeds)
				}
			})
		}
	}
}

func TestDailyBudgetIsAHardCap(t *testing.T) {
	env := enginetest.New(t, "[realtime]\ndaily_budget = 4\n", nil)
	for i := 0; i < 5; i++ {
		env.Engine.PollOnce(ctx)
		env.Clock.Advance(time.Minute)
	}
	if got := env.Fetcher.CallCount(); got != 4 {
		t.Fatalf("made %d requests with a budget of 4", got)
	}
	env.Clock.Advance(24 * time.Hour) // new day, new budget
	env.Engine.PollOnce(ctx)
	if env.Fetcher.CallCount() == 4 {
		t.Fatal("budget did not reset the next day")
	}
}

func TestOtherDatesLoadOnDemand(t *testing.T) {
	env := enginetest.New(t, "", nil)
	thu := time.Date(2026, 10, 8, 16, 0, 0, 0, enginetest.Sydney)
	s1, err := env.Engine.SnapshotFor(thu)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := env.Engine.SnapshotFor(thu)
	if s1 != s2 || s1.Realtime || s1.Date.Format("2006-01-02") != "2026-10-08" {
		t.Fatalf("other-date snapshot not cached or wrong: %v %v", s1.Date, s1 == s2)
	}
	if got := s1.Secs(thu); got != 16*3600 {
		t.Errorf("Secs = %d", got)
	}
	if !s1.Clock(16 * 3600).Equal(thu) {
		t.Errorf("Clock = %v", s1.Clock(16*3600))
	}
}

const noPresets = `
[server]
public_url = "https://gym.example.com"
`

func TestStartsEmptyAndLoadsLinesOnDemand(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	e := env.Engine
	if len(e.Lines()) != 0 {
		t.Fatalf("lines before any request: %v", e.Lines())
	}
	if s, _ := e.SnapshotFor(env.Clock.Now()); len(s.Day.Trips) != 0 || len(e.Health().Feeds) != 0 {
		t.Fatalf("nothing should be loaded or polled yet: %d trips, %d feeds", len(s.Day.Trips), len(e.Health().Feeds))
	}

	metro := lines.MustSet("metro M1")
	if err := e.Ensure(metro); err != nil {
		t.Fatal(err)
	}
	s1, _ := e.SnapshotFor(env.Clock.Now())
	if len(s1.Day.Trips) == 0 || len(e.Health().Feeds) != 1 {
		t.Fatalf("after M1: %d trips, %d feeds", len(s1.Day.Trips), len(e.Health().Feeds))
	}
	// Already covered: no reload.
	if err := e.Ensure(metro); err != nil {
		t.Fatal(err)
	}
	if s2, _ := e.SnapshotFor(env.Clock.Now()); s2 != s1 {
		t.Error("a covered request must not reload the timetable")
	}

	if err := e.Ensure(lines.MustSet("train T9", "bus 288")); err != nil {
		t.Fatal(err)
	}
	s3, _ := e.SnapshotFor(env.Clock.Now())
	if len(s3.Day.Trips) <= len(s1.Day.Trips) || len(e.Lines()) != 3 || len(e.Health().Feeds) != 3 {
		t.Errorf("after growing: %d trips, lines %v, %d feeds", len(s3.Day.Trips), e.Lines(), len(e.Health().Feeds))
	}
	// Other dates reflect the grown set too.
	thu := time.Date(2026, 10, 8, 16, 0, 0, 0, enginetest.Sydney)
	if s, _ := e.SnapshotFor(thu); len(s.Day.TripIndex) == 0 {
		t.Error("other dates should load the grown set")
	}
}

func TestLoadedLinesAreCapped(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	set := lines.Set{}
	for i := 0; i <= engine.MaxLoadedLines; i++ {
		set[lines.Key{Mode: lines.Bus, Name: fmt.Sprint(i)}] = true
	}
	if err := env.Engine.Ensure(set); !errors.Is(err, engine.ErrTooManyLines) {
		t.Errorf("want ErrTooManyLines, got %v", err)
	}
	if len(env.Engine.Lines()) != 0 {
		t.Error("a rejected request must not change the loaded lines")
	}
}

func TestUnknownLinesAreRejected(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	err := env.Engine.Ensure(lines.MustSet("bus 288", "bus nosuch"))
	if !errors.Is(err, engine.ErrUnknownLine) || !strings.Contains(err.Error(), "bus nosuch") {
		t.Errorf("want ErrUnknownLine naming the line, got %v", err)
	}
	if len(env.Engine.Lines()) != 0 {
		t.Error("a rejected request must not change the loaded lines")
	}
	if err := env.Engine.Ensure(lines.MustSet("bus 288")); err != nil {
		t.Errorf("a real line: %v", err)
	}
}

func TestUnusedLinesArePruned(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	e := env.Engine
	if err := e.Ensure(lines.MustSet("metro M1", "bus 288")); err != nil {
		t.Fatal(err)
	}
	env.Clock.Advance(10 * 24 * time.Hour)
	if err := e.Ensure(lines.MustSet("metro M1")); err != nil { // covered: counts as use without a reload
		t.Fatal(err)
	}
	env.Clock.Advance(5 * 24 * time.Hour)
	e.PruneLines()
	if got := e.Lines(); len(got) != 1 || !got[lines.Key{Mode: lines.Metro, Name: "M1"}] {
		t.Errorf("after pruning: %v", got)
	}
	if err := e.Ensure(lines.MustSet("bus 288")); err != nil || len(e.Lines()) != 2 {
		t.Errorf("a pruned line loads again on demand: %v %v", err, e.Lines())
	}

	// The built-in gyms' lines are never pruned.
	env = enginetest.New(t, "", nil)
	env.Clock.Advance(60 * 24 * time.Hour)
	env.Engine.PruneLines()
	if got := len(env.Engine.Lines()); got != len(enginetest.Preload) {
		t.Errorf("preloaded lines were pruned: %d of %d left", got, len(enginetest.Preload))
	}
}

func TestCatalogListsEveryLineAtAStop(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil) // no lines loaded: the catalogue still knows the network
	cat := env.Engine.Catalog()
	if cat == nil {
		t.Fatal("catalogue not built")
	}
	near := cat.Near(geo.Point{Lat: -33.7727, Lon: 151.0821}, 300, env.Engine.RoutingOptions())
	if len(near) == 0 {
		t.Fatal("no stops near Epping")
	}
	seen := map[string]bool{}
	for _, n := range near {
		for _, k := range n.Lines {
			seen[k.String()] = true
		}
	}
	if !seen["metro M1"] || !seen["train T9"] {
		t.Errorf("lines near Epping: %v", seen)
	}
	for i := 1; i < len(near); i++ {
		if near[i].WalkS < near[i-1].WalkS {
			t.Fatal("not nearest first")
		}
	}
}

func TestSuggestFindsTheLinesBetweenTwoPlaces(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	var steps []engine.SuggestProgress
	results, err := env.Engine.Suggest(ctx,
		engine.SuggestPlace{Pos: geo.Point{Lat: -33.7727, Lon: 151.0821}},         // Epping
		[]engine.SuggestPlace{{Pos: geo.Point{Lat: -33.807948, Lon: 151.150629}}}, // Lane Cove
		1200, func(p engine.SuggestProgress) { steps = append(steps, p) })
	if err != nil || len(results) != 1 {
		t.Fatal(err, results)
	}
	// Two days, each read and then searched one departure time after another: always forward, to the end.
	stages := ""
	for i, s := range steps {
		if i > 0 && s.Fraction < steps[i-1].Fraction {
			t.Fatalf("progress went back at step %d: %v", i, steps)
		}
		if i == 0 || s.Stage != steps[i-1].Stage {
			stages += s.Stage + " "
		}
	}
	if stages != "reading searching reading searching " || len(steps) < 40 || steps[0].Fraction != 0 || steps[len(steps)-1].Fraction != 1 {
		t.Errorf("progress: %q in %d steps, from %v to %v", stages, len(steps), steps[0], steps[len(steps)-1])
	}
	res := results[0]
	if len(res.Windows) == 0 || len(res.Lines) == 0 || len(res.Itineraries) == 0 {
		t.Fatalf("suggest: %+v", res)
	}
	have := map[string]suggestLine{}
	for _, l := range res.Lines {
		have[l.Line.String()] = suggestLine{l.Share, l.Recommended}
	}
	if m := have["metro M1"]; !m.rec {
		t.Errorf("metro M1 should be recommended Epping → Lane Cove: %v", have)
	}
	if len(env.Engine.Lines()) != 0 {
		t.Error("suggesting must not load lines into the routable timetable")
	}
}

type suggestLine struct {
	share float64
	rec   bool
}

func TestSuggestRunsOneAtATimeAndNeedsStops(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	_, err := env.Engine.Suggest(ctx, engine.SuggestPlace{Pos: geo.Point{Lat: -20, Lon: 130}},
		[]engine.SuggestPlace{{Pos: geo.Point{Lat: -33.8, Lon: 151.15}}}, 1200, nil)
	if !errors.Is(err, engine.ErrNoStops) {
		t.Errorf("want ErrNoStops, got %v", err)
	}
}

func TestApproachFollowsStreetsWhenTheyAreKnown(t *testing.T) {
	env := enginetest.New(t, "", nil)
	e := env.Engine
	snap, _ := e.SnapshotFor(env.Clock.Now())
	epping := geo.Point{Lat: -33.7727, Lon: 151.0821}
	o := e.RoutingOptions()

	est := e.Approach(snap.Net, epping, 400, o, nil)
	if est.Streets || len(est.Access) == 0 {
		t.Fatalf("without a street network: streets=%v stops=%d", est.Streets, len(est.Access))
	}
	e.SetWalker(walktest.Grid(t, epping))
	st := e.Approach(snap.Net, epping, 400, o, nil)
	if !st.Streets || len(st.Access) == 0 {
		t.Fatalf("with streets: streets=%v stops=%d", st.Streets, len(st.Access))
	}
	secs := func(a engine.Approach) map[int32]int32 {
		m := map[int32]int32{}
		for _, x := range a.Access {
			m[x.Stop] = x.Secs
		}
		return m
	}
	differs := false
	for stop, s := range secs(st) {
		if s != secs(est)[stop] {
			differs = true
		}
		if pts, ok := st.Path(stop); !ok || len(pts) < 2 {
			t.Errorf("no walking path to stop %d", stop)
		}
	}
	if !differs {
		t.Error("street times should differ from the straight-line estimate")
	}
	// A place off the map falls back to the estimate rather than failing.
	far := e.Approach(snap.Net, geo.Point{Lat: -33.80, Lon: 151.20}, 400, o, nil)
	if far.Streets {
		t.Error("a place outside the street network must fall back to estimates")
	}
	if near, streets := e.NearbyStops(e.Catalog(), epping, 300, o); !streets || len(near) == 0 {
		t.Errorf("nearby stops with streets: %v %d", streets, len(near))
	}
}

// A place with no stop within the longest walk uses the nearest stop and any up to 500 m further, never past 3 km.
func TestApproachFallsBackToTheBand(t *testing.T) {
	env := enginetest.New(t, "", nil)
	e := env.Engine
	snap, _ := e.SnapshotFor(env.Clock.Now())
	o := e.RoutingOptions()
	epping := geo.Point{Lat: -33.7727, Lon: 151.0821}
	home := geo.Point{Lat: epping.Lat + 0.009, Lon: epping.Lon} // 1 km north
	dist := map[int32]float64{}
	nearest := math.Inf(1)
	for _, a := range snap.Net.StopsNear(home, 5000, o) {
		dist[a.Stop] = geo.DistanceM(home, snap.Day.Stops[a.Stop].Pos)
		nearest = min(nearest, dist[a.Stop])
	}
	if nearest < 400 || nearest > 2500 {
		t.Fatalf("the fixture's nearest stop is %.0f m away; the test wants a place 400 m to 2.5 km out", nearest)
	}
	short := nearest - 100 // nothing within the longest walk

	ap := e.Approach(snap.Net, home, short, o, nil)
	if math.Abs(ap.StretchedM-nearest) > 1 || len(ap.Access) == 0 {
		t.Fatalf("straight-line band: stretched %.0f m (nearest %.0f), %d stops", ap.StretchedM, nearest, len(ap.Access))
	}
	in := map[int32]bool{}
	for _, a := range ap.Access {
		in[a.Stop] = true
	}
	for s, d := range dist {
		if want := d <= nearest+engine.BandM; in[s] != want {
			t.Errorf("stop %d at %.0f m: in the band %v, want %v", s, d, in[s], want)
		}
	}
	if within := e.Approach(snap.Net, home, nearest+50, o, nil); within.StretchedM != 0 || len(within.Access) == 0 {
		t.Errorf("a stop within the longest walk: stretched %.0f, %d stops", within.StretchedM, len(within.Access))
	}

	// Along the streets: the band is measured on foot, and every walk in it is within 500 m of the shortest.
	e.SetWalker(walktest.Grid(t, home))
	snap, _ = e.SnapshotFor(env.Clock.Now())
	st := e.Approach(snap.Net, home, short, o, nil)
	if !st.Streets || st.StretchedM < nearest || len(st.Access) == 0 {
		t.Fatalf("street band: streets %v, stretched %.0f m (crow %.0f), %d stops", st.Streets, st.StretchedM, nearest, len(st.Access))
	}
	for _, a := range st.Access {
		if m := float64(a.Secs) * o.WalkSpeedMps; m > st.StretchedM+engine.BandM+2 {
			t.Errorf("stop %d is %.0f m on foot; the band ends at %.0f", a.Stop, m, st.StretchedM+engine.BandM)
		}
		if _, ok := st.Path(a.Stop); !ok {
			t.Errorf("no street path to stop %d", a.Stop)
		}
	}
	if near, _ := e.NearbyStops(e.Catalog(), home, short, o); len(near) == 0 {
		t.Error("setup's nearby stops should fall back to the band too")
	}

	// Past 3 km there are no stops.
	if far := e.Approach(snap.Net, geo.Point{Lat: -34.2, Lon: 150.5}, 1000, o, nil); len(far.Access) != 0 {
		t.Errorf("a place far from the lines got %d stops", len(far.Access))
	}
}

// Lines the trip doesn't use don't count: their stops are left out, and the band starts at the nearest stop on the
// trip's lines, not at a nearer one that only serves someone else's.
func TestApproachOnlyCountsTheTripsLines(t *testing.T) {
	env := enginetest.New(t, "", nil)
	e := env.Engine
	snap, _ := e.SnapshotFor(env.Clock.Now())
	o := e.RoutingOptions()
	home := geo.Point{Lat: -33.7727 + 0.009, Lon: 151.0821} // 1 km north of Epping
	all := e.Approach(snap.Net, home, 100, o, nil)
	if len(all.Access) == 0 {
		t.Fatal("the fixture has no stops near the place")
	}
	near := slices.MinFunc(all.Access, func(a, b raptor.Access) int { return cmp.Compare(a.Secs, b.Secs) })
	nearRoutes := snap.Net.RoutesAt(near.Stop)
	// The routes at the nearest stop that shares none with the nearest.
	var routes []int32
	for _, a := range all.Access {
		if rs := snap.Net.RoutesAt(a.Stop); !slices.ContainsFunc(rs, func(r int32) bool { return slices.Contains(nearRoutes, r) }) {
			routes = rs
			break
		}
	}
	if routes == nil {
		t.Fatal("the fixture needs a stop near the place on other routes than the nearest one")
	}
	allow := func(r int32) bool { return slices.Contains(routes, r) }
	nearest := math.Inf(1)
	for _, a := range snap.Net.StopsNear(home, engine.BandCapM, o) {
		if snap.Net.Serves(a.Stop, allow) {
			nearest = min(nearest, geo.DistanceM(home, snap.Day.Stops[a.Stop].Pos))
		}
	}

	ap := e.Approach(snap.Net, home, 100, o, allow)
	if len(ap.Access) == 0 || math.Abs(ap.StretchedM-nearest) > 1 || ap.StretchedM <= all.StretchedM {
		t.Errorf("band starts at %.0f m, want the nearest stop on the lines at %.0f m (any line: %.0f m); %d stops",
			ap.StretchedM, nearest, all.StretchedM, len(ap.Access))
	}
	for _, a := range ap.Access {
		if !snap.Net.Serves(a.Stop, allow) {
			t.Errorf("stop %d isn't on the trip's lines", a.Stop)
		}
	}
}

func footpathTotals(n *raptor.Network) (pairs int, secs int64) {
	for _, fps := range n.Footpaths {
		for _, f := range fps {
			pairs++
			secs += int64(f.Secs)
		}
	}
	return
}

func TestTransfersBetweenStopsFollowTheStreetsToo(t *testing.T) {
	env := enginetest.New(t, "", nil)
	e := env.Engine
	epping := geo.Point{Lat: -33.7727, Lon: 151.0821}
	before, _ := e.SnapshotFor(env.Clock.Now())
	pairs0, secs0 := footpathTotals(before.Net)
	if pairs0 == 0 {
		t.Fatal("the fixture should have walking transfers")
	}

	// Streets all around: transfers are retimed along them, none dropped.
	e.SetWalker(walktest.Grid(t, epping))
	after, _ := e.SnapshotFor(env.Clock.Now())
	pairs1, secs1 := footpathTotals(after.Net)
	if secs1 == secs0 {
		t.Error("transfer times should follow the streets, not the straight line")
	}
	if pairs1 == 0 || pairs1 > pairs0 {
		t.Errorf("transfers before %d, with streets %d", pairs0, pairs1)
	}

	// Streets only right at the station: stops beyond them can't be walked to, so those transfers disappear
	// (it wasn't real to walk there), and the station's own stay.
	b := &walk.Builder{MinComponent: 1}
	id := func(i, j int) int64 { return int64(1 + i*100 + j) }
	for i := 0; i < 5; i++ {
		var row, col []int64
		for j := 0; j < 5; j++ {
			row, col = append(row, id(i, j)), append(col, id(j, i))
		}
		b.AddWay(map[string]string{"highway": "footway"}, row)
		b.AddWay(map[string]string{"highway": "footway"}, col)
	}
	b.Prepare()
	for i := 0; i < 5; i++ {
		for j := 0; j < 5; j++ {
			b.AddNode(id(i, j), epping.Lat+float64(i-2)*0.0004, epping.Lon+float64(j-2)*0.0004)
		}
	}
	small, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	e.SetWalker(small)
	last, _ := e.SnapshotFor(env.Clock.Now())
	if pairs2, _ := footpathTotals(last.Net); pairs2 >= pairs1 {
		t.Errorf("transfers with a tiny street network (%d) should be fewer than with a full one (%d)", pairs2, pairs1)
	}
}

func TestLoadedLinesSurviveARestart(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	if err := env.Engine.Ensure(lines.MustSet("metro M1", "bus 288")); err != nil {
		t.Fatal(err)
	}
	after := env.Restart(t)
	s, _ := after.Engine.SnapshotFor(after.Clock.Now())
	if len(after.Engine.Lines()) != 2 || len(s.Day.Trips) == 0 || len(after.Engine.Health().Feeds) != 2 {
		t.Fatalf("the saved lines should be loaded and polled before any request: %v, %d trips, %d feeds",
			after.Engine.Lines(), len(s.Day.Trips), len(after.Engine.Health().Feeds))
	}

	// Lines not named for two weeks are left behind, as pruning would.
	env.Clock.Advance(13 * 24 * time.Hour)
	if err := after.Engine.Ensure(lines.MustSet("train T9")); err != nil {
		t.Fatal(err)
	}
	env.Clock.Advance(2 * 24 * time.Hour) // M1 and 288 last named 15 days ago, T9 2
	if got := env.Restart(t).Engine.Lines(); len(got) != 1 || !got[lines.Key{Mode: lines.Train, Name: "T9"}] {
		t.Errorf("after a restart: %v; want only the line named within two weeks", got)
	}
}

func TestPrefetchLoadsInTheBackground(t *testing.T) {
	env := enginetest.NewWith(t, noPresets, nil)
	e := env.Engine
	if err := e.Prefetch(lines.MustSet("metro M1", "bus nosuch")); err != nil {
		t.Fatal(err)
	}
	if err := e.Prefetch(lines.MustSet("bus 288")); err != nil { // merged into the load under way, or the next
		t.Fatal(err)
	}
	want := lines.MustSet("metro M1", "bus 288")
	for deadline := time.Now().Add(30 * time.Second); len(e.Lines()) < len(want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("lines after prefetching: %v", e.Lines())
		}
	}
	if got := e.Lines(); len(got) != 2 || !got[lines.Key{Mode: lines.Metro, Name: "M1"}] || !got[lines.Key{Mode: lines.Bus, Name: "288"}] {
		t.Errorf("lines after prefetching: %v (unknown lines are skipped)", got)
	}
	if after := env.Restart(t); len(after.Engine.Lines()) != 2 {
		t.Errorf("prefetched lines should be saved too: %v", after.Engine.Lines())
	}

	set := lines.Set{}
	for i := 0; i <= engine.MaxLoadedLines; i++ {
		set[lines.Key{Mode: lines.Bus, Name: fmt.Sprint(i)}] = true
	}
	if err := enginetest.NewWith(t, noPresets, nil).Engine.Prefetch(set); err != nil {
		t.Errorf("unknown lines are skipped, so they can't go over the cap: %v", err)
	}
}
