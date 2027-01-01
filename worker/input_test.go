//go:build !js

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// inputScript runs the Worker's Go side in Node, with a bucket in memory and
// a queue that delivers each message at once.
const inputScript = `
const fs = require("node:fs");
require(process.argv[2]);
const objects = new Map();
let version = 0;
const BUCKET = {
  async get(key, o) {
    const v = objects.get(key);
    if (!v) return null;
    const r = o?.range, data = r ? v.data.slice(r.offset, r.offset + r.length) : v.data.slice();
    return { etag: v.etag, size: v.data.length, arrayBuffer: async () => data.buffer };
  },
  async put(key, value) {
    const v = { etag: String(++version), data: new Uint8Array(value) };
    objects.set(key, v);
    return { etag: v.etag };
  },
  async head(key) { const v = objects.get(key); return v ? { etag: v.etag, uploaded: new Date() } : null; },
  async delete(key) { objects.delete(key); },
};
const JOBS = { async send(job) {
  await globalThis.__goWorkerFetch(new Request("https://queue/run", { method: "POST", body: JSON.stringify({ job, attempts: 1 }) }), env, {});
} };
const env = { BUCKET, JOBS, JOBS_TOKEN: "t", GRID_PREFIX: "world", MAX_CHUNKS: "200" };
(async () => {
  console.log = () => {}; // the service logs each job
  const go = new Go();
  const { instance } = await WebAssembly.instantiate(fs.readFileSync(process.argv[3]), go.importObject);
  go.run(instance);
  const answers = [];
  for (const [method, path, body] of JSON.parse(process.argv[4])) {
    const r = await globalThis.__goWorkerFetch(new Request("https://x" + path, { method, headers: { authorization: "Bearer t" }, body: body && JSON.stringify(body) }), env, {});
    answers.push({ status: r.status, body: JSON.parse(await r.text()) });
  }
  fs.writeSync(1, JSON.stringify(answers));
  process.exit(0);
})();
`

type inputAnswer struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

func askService(t *testing.T, requests []any) []inputAnswer {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	dir := t.TempDir()
	wasm, js := filepath.Join(dir, "app.wasm"), filepath.Join(dir, "run.cjs")
	build := exec.Command("go", "build", "-o", wasm, ".")
	build.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.WriteFile(js, []byte(inputScript), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	list, err := json.Marshal(requests)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, js, filepath.Join(string(bytes.TrimSpace(root)), "lib", "wasm", "wasm_exec.js"), wasm, string(list))
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var answers []inputAnswer
	if err := json.Unmarshal(out, &answers); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return answers
}

// A job with a field that the service doesn't know can't run as written, so it
// is refused. A bad /cell request gets a 4xx.
func TestBadInputIsRefused(t *testing.T) {
	const cell = "/cell?layer=surface&lon=12.03&lat=47.08"
	update := func(id, merge string, value int) string {
		return `{"id": "` + id + `", "update": {"layer": "surface", ` + merge + `"source": {"plane": {"box": [12.02, 47.07, 12.04, 47.09], "value": ` + string(rune('0'+value)) + `}}}}`
	}
	steps := []struct {
		name, method, path, job string
		status                  int
		body                    string // wanted in the answer
	}{
		{"create a layer", "POST", "/jobs", `{"id": "a", "layer": {"name": "surface", "data_type": "float32", "native": "25m"}}`, 202, ""},
		{"set some cells to 5", "POST", "/jobs", update("b", "", 5), 202, ""},
		{"read one", "GET", cell, "", 200, `"value":5`},
		{`add 1, with "marge" for "merge"`, "POST", "/jobs", update("c", `"marge": "add", `, 1), 400, "marge"},
		{"read it again", "GET", cell, "", 200, `"value":5`},
		{`a layer with "scale" for "scale_factor"`, "POST", "/jobs", `{"id": "d", "layer": {"name": "heights", "data_type": "int32", "fill": -2147483648, "native": "25m", "scale": 0.01}}`, 400, "scale"},
		{"a cell of a layer that isn't there", "GET", "/cell?layer=nope&lon=12.03&lat=47.08", "", 404, ""},
		{"a cell at 95° north", "GET", "/cell?layer=surface&lon=12.03&lat=95", "", 400, ""},
		{"a cell at NaN", "GET", "/cell?layer=surface&lon=NaN&lat=47.08", "", 400, ""},
	}
	var requests []any
	for _, s := range steps {
		r := []any{s.method, s.path}
		if s.job != "" {
			r = append(r, json.RawMessage(s.job))
		}
		requests = append(requests, r)
	}
	for i, a := range askService(t, requests) {
		s := steps[i]
		if a.Status != s.status || !bytes.Contains(a.Body, []byte(s.body)) {
			t.Errorf("%s: %d, want %d %s: %s", s.name, a.Status, s.status, s.body, a.Body)
		}
	}
}
