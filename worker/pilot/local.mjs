import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { convertV4MiniflareOptions, Miniflare } from "miniflare";
import { runMatrix } from "./matrix.mjs";

const root = resolve(import.meta.dirname, "../..");
const module = async (name, type) => ({ path: join(root, name), type, contents: await readFile(join(root,name)) });
const deadline = Date.now() + 900000;
const mf = new Miniflare(convertV4MiniflareOptions({
  modulesRoot: root,
  modules: [
    await module("worker/pilot/worker.mjs", "ESModule"),
    await module("worker/pilot/budget.mjs", "ESModule"),
    await module("worker/pilot/build/wasm_exec.js", "ESModule"),
    await module("worker/pilot/build/app.wasm", "CompiledWasm"),
    await module("consistency/testdata/copernicus_N70_E023.tif", "Data"),
    await module("consistency/testdata/copernicus_N70_E023_34.bin", "Data"),
  ],
  compatibilityDate: "2026-10-01",
  r2Buckets: ["BUCKET"],
  bindings: {
    PILOT_TOKEN: "local-pilot-token",
    PILOT_PREFIX: "kvalsund/v1/local-test/",
    PILOT_DEADLINE: String(deadline),
    CLEANUP_DEADLINE: String(deadline+86400000),
  },
  cf: false,
}));

try {
  const request = (path, method) => mf.dispatchFetch("http://localhost" + path,
    { method, headers: { authorization: "Bearer local-pilot-token" } });
  assert.equal((await mf.dispatchFetch("http://localhost/ingest", { method: "POST" })).status, 401);
  assert.equal((await request("/read/9", "GET")).status, 404);
  const result = await runMatrix(request, entry => console.log(JSON.stringify(entry)), { waitAfterTransportFailure: false });
  assert.equal(result.error, null);
  assert.equal(result.cleaned, true);
  const bucket = await mf.getR2Bucket("BUCKET");
  assert.equal((await bucket.list()).objects.length, 0);
  // Verify a duplicate slot while its receipt exists in a local-only bucket.
  // After the matrix cleanup, a fresh mock receipt stands in for a claimed slot.
  await bucket.put("kvalsund/v1/local-test/_pilot/read-1", new Uint8Array([1]));
  assert.equal((await request("/read/1","GET")).status,400);
  await bucket.delete("kvalsund/v1/local-test/_pilot/read-1");
  assert.equal((await bucket.list()).objects.length,0);
} finally {
  await mf.dispose();
}
