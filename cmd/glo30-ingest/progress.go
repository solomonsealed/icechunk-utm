package main

import (
	"encoding/json"
	"io"
	"sync"
	"time"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
)

type activeZone struct {
	Attempt    int       `json:"attempt"`
	Candidates int       `json:"candidates_processed"`
	Total      int       `json:"candidate_total"`
	Started    time.Time `json:"started_at"`
}

type progressEvent struct {
	Time              time.Time             `json:"time"`
	Elapsed           float64               `json:"elapsed_seconds"`
	Stage             string                `json:"stage"`
	Event             string                `json:"event"`
	Zone              string                `json:"zone,omitempty"`
	ZoneSeconds       float64               `json:"zone_elapsed_seconds,omitempty"`
	Chunks            int                   `json:"chunks_written,omitempty"`
	Snapshot          string                `json:"snapshot,omitempty"`
	NativeCompleted   int                   `json:"native_zones_completed"`
	OverviewCompleted int                   `json:"overview_zones_completed"`
	Zones             int                   `json:"planned_zones"`
	NativeCandidates  int                   `json:"native_candidates_completed"`
	NativeTotal       int                   `json:"native_candidates_total"`
	Active            map[string]activeZone `json:"active_zones,omitempty"`
	Bytes             int64                 `json:"repository_bytes"`
	Objects           int                   `json:"repository_objects_reserved"`
	Source            *glo30.LocalStats     `json:"local_source,omitempty"`
}

// Native chunks notify progress frequently; only stage transitions and a
// periodic heartbeat write JSON lines. Candidate counts include nodata
// windows, while completed zone counts correspond to durable commits.
type jobProgress struct {
	mu              sync.Mutex
	out             io.Writer
	started         time.Time
	stageName       string
	store           *localBudget
	source          func() glo30.LocalStats
	plan            *ingestPlan
	targets         map[space.Zone]int
	overviewTargets map[space.Zone]int
	active          map[string]activeZone
	nativeDone      map[space.Zone]bool
	overviewDone    map[space.Zone]bool
	stop            chan struct{}
	stopped         chan struct{}
}

func newJobProgress(out io.Writer, p *ingestPlan) *jobProgress {
	j := &jobProgress{out: out, started: time.Now(), plan: p,
		targets: map[space.Zone]int{}, overviewTargets: map[space.Zone]int{}, active: map[string]activeZone{},
		nativeDone: map[space.Zone]bool{}, overviewDone: map[space.Zone]bool{},
		stop: make(chan struct{}), stopped: make(chan struct{})}
	for _, c := range p.Full.Candidates {
		z, err := space.ParseZone(c.Zone)
		if err == nil {
			j.targets[z] = c.Levels[space.M25.String()]
			for _, level := range space.M25.Overviews() {
				j.overviewTargets[z] += c.Levels[level.String()]
			}
		}
	}
	go func() {
		defer close(j.stopped)
		timer := time.NewTicker(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-j.stop:
				return
			case <-timer.C:
				j.mu.Lock()
				j.emit("heartbeat", "", "", 0, 0)
				j.mu.Unlock()
			}
		}
	}()
	return j
}

func (j *jobProgress) close() {
	close(j.stop)
	<-j.stopped
}

func (j *jobProgress) emit(event, zone, snapshot string, elapsed float64, chunks int) {
	now := time.Now()
	e := progressEvent{Time: now.UTC(), Elapsed: now.Sub(j.started).Seconds(), Stage: j.stageName,
		Event: event, Zone: zone, Snapshot: snapshot, ZoneSeconds: elapsed, Chunks: chunks,
		NativeCompleted: len(j.nativeDone), OverviewCompleted: len(j.overviewDone), Zones: len(j.plan.Zones),
		NativeTotal: j.plan.NativeChunks, Active: j.active}
	for z := range j.nativeDone {
		e.NativeCandidates += j.targets[z]
	}
	if j.store != nil {
		e.Bytes, e.Objects = j.store.usage()
	}
	if j.source != nil {
		stats := j.source()
		e.Source = &stats
	}
	// These diagnostic records must not change the transaction's result.
	_ = json.NewEncoder(j.out).Encode(e)
}

func (j *jobProgress) stage(name string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.stageName = name
	j.emit("stage", "", "", 0, 0)
}

func (j *jobProgress) repository(st *localBudget) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.store = st
}

func (j *jobProgress) setSource(stats func() glo30.LocalStats) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.source = stats
}

func (j *jobProgress) resume(h history) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for z := range h.completed {
		j.nativeDone[z] = true
	}
	for z := range h.overviewZones {
		j.overviewDone[z] = true
	}
}

func (j *jobProgress) native(p utmdb.IngestProgress) {
	j.mu.Lock()
	defer j.mu.Unlock()
	zone := p.Zone.String()
	state := j.active[zone]
	var elapsed float64
	var snapshot string
	switch p.Phase {
	case "started":
		j.active[zone] = activeZone{Attempt: p.Attempt, Total: j.targets[p.Zone], Started: time.Now().UTC()}
	case "candidate":
		state.Candidates++
		j.active[zone] = state
		return
	case "committed", "skipped":
		j.nativeDone[p.Zone] = true
		delete(j.active, zone)
		if p.Phase == "committed" {
			snapshot = p.Snapshot.String()
		}
	case "retry":
		delete(j.active, zone)
	}
	if !state.Started.IsZero() {
		elapsed = time.Since(state.Started).Seconds()
	}
	j.emit(p.Phase, zone, snapshot, elapsed, p.Chunks)
}

func (j *jobProgress) overview(z space.Zone, phase string, chunks int, snapshot string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	zone := z.String()
	var elapsed float64
	if phase == "started" {
		j.active[zone] = activeZone{Started: time.Now().UTC(), Total: j.overviewTargets[z]}
	} else {
		if state := j.active[zone]; !state.Started.IsZero() {
			elapsed = time.Since(state.Started).Seconds()
		}
		j.overviewDone[z] = true
		delete(j.active, zone)
	}
	j.emit(phase, zone, snapshot, elapsed, chunks)
}

func (j *jobProgress) overviewCandidate(z space.Zone, _ space.Level) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	state := j.active[z.String()]
	state.Candidates++
	j.active[z.String()] = state
}
