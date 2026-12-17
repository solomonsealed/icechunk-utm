package job

import (
	"context"
	"fmt"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/space"
)

// BenchmarkJobSize runs the Largest staging case on in-memory storage with the
// Worker's Go memory and cache settings. See "Job size" in ../README.md.
func BenchmarkJobSize(b *testing.B) {
	// As in ../main.go.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(96 << 20))
	opts := &icechunk.Options{CacheBytes: 32 << 20}
	for _, chunks := range []int{100, 200, 300, 400} {
		for _, merge := range []string{"replace", "add"} {
			b.Run(fmt.Sprintf("chunks=%d/merge=%s", chunks, merge), func(b *testing.B) {
				box := covering(chunks)
				ctx := b.Context()
				st := &timedStorage{Memory: storage.NewMemory(nil)}
				r := &Runner{Grid: st, Options: opts, Service: "bench"}
				if _, err := r.Run(ctx, &Job{ID: "layer", Layer: &Layer{Name: "surface", DataType: "float32", Native: "25m"}}); err != nil {
					b.Fatal(err)
				}
				// The box holds values already, as it did on staging.
				if _, err := r.Run(ctx, planeJob("before", box, "")); err != nil {
					b.Fatal(err)
				}
				var written int
				var first, last, commit time.Duration
				cpu0, hasCPU := processCPU()
				gc0 := gcCPU()
				b.ResetTimer()
				for i := range b.N {
					st.puts = st.puts[:0]
					out, err := r.Run(ctx, planeJob(fmt.Sprint(i), box, merge))
					if err != nil {
						b.Fatal(err)
					}
					end := clock()
					var n int
					for _, c := range out.Chunks {
						n += c
					}
					if n != len(st.puts) || n < 4 {
						b.Fatalf("update wrote %d chunks and made %d chunk puts, want at least four and one put per chunk", n, len(st.puts))
					}
					written += n
					q := n / 4
					first += (st.puts[q] - st.puts[0]) / time.Duration(q)
					last += (st.puts[n-1] - st.puts[n-1-q]) / time.Duration(q)
					commit += end - st.puts[n-1]
				}
				b.StopTimer()
				cpu1, _ := processCPU()
				per := func(s float64) float64 { return s * 1000 / float64(written) }
				ms := func(d time.Duration) float64 { return d.Seconds() * 1000 / float64(b.N) }
				b.ReportMetric(float64(written)/float64(b.N), "chunks")
				b.ReportMetric(per(b.Elapsed().Seconds()), "ms/chunk")
				if hasCPU {
					b.ReportMetric(per((cpu1 - cpu0).Seconds()), "cpu-ms/chunk")
				}
				b.ReportMetric(per(gcCPU()-gc0), "gc-ms/chunk")
				b.ReportMetric(ms(first), "first-ms/chunk")
				b.ReportMetric(ms(last), "last-ms/chunk")
				b.ReportMetric(ms(commit), "commit-ms")
			})
		}
	}
}

func planeJob(id string, box space.Box, merge string) *Job {
	return &Job{ID: id, Update: &Update{Layer: "surface", Merge: merge, Source: Source{
		Plane: &Plane{Box: [4]float64{box.West, box.South, box.East, box.North}, Value: 7},
	}}}
}

// covering uses the same box and increments as Largest in ../cases.
func covering(chunks int) space.Box {
	lat := 47.05
	box := space.Box{West: 15, South: lat, East: 15, North: lat + 0.2}
	count := func() int {
		n := 0
		for _, w := range space.Cover(box, space.M25) {
			for range w.Chunks(1000) {
				n++
			}
		}
		return n
	}
	for count() < chunks {
		box.East += 0.05
		if box.East > 17.9 {
			box.North += 0.2
			box.East = 15
		}
	}
	return box
}

// timedStorage records the clock as each chunk is written.
type timedStorage struct {
	*storage.Memory
	puts []time.Duration
}

func (s *timedStorage) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	v, err := s.Memory.Put(ctx, key, data, opts)
	if strings.HasPrefix(key, "chunks/") {
		s.puts = append(s.puts, clock())
	}
	return v, err
}

var started = time.Now()

// clock returns the process's CPU time, or the wall time since it started.
func clock() time.Duration {
	if d, ok := processCPU(); ok {
		return d
	}
	return time.Since(started)
}

// gcCPU returns the runtime's estimate of the CPU seconds garbage collection
// has used.
func gcCPU() float64 {
	s := []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}}
	metrics.Read(s)
	return s[0].Value.Float64()
}
