// The client issues exactly one writer and eight reads, serially.
// A failed write/read ends that stage without retry. Cleanup has one retry;
// each cleanup invocation can make at most two lists.
import assert from "node:assert/strict";

export async function runMatrix(send, record = () => {}, { waitAfterTransportFailure = true } = {}) {
  let failed, transportWait = 0, expectedSnapshot;
  const stages = [];
  async function call(path, method, timeout) {
    const start = performance.now();
    let response;
    try {
      response = await send(path, method, timeout);
    } catch (err) {
      // The Worker deadline is shorter than the client timeout, but a lost
      // connection can leave an in-flight request. Give it time to settle
      // before deleting its objects. No further read/write is issued.
      transportWait = timeout;
      const entry = { path, status: null, elapsed_ms: performance.now() - start, error: String(err) };
      stages.push(entry);
      await record(entry);
      throw err;
    }
    const entry = { path, status: response.status, elapsed_ms: performance.now() - start };
    try {
      entry.body = await response.json();
    } catch {
      entry.body = { error: "pilot returned a non-JSON response; operation counts unknown" };
    }
    stages.push(entry);
    await record(entry);
    if (!response.ok || !entry.body.result) throw new Error(`${path}: HTTP ${response.status} ${entry.body.error ?? ""}`);
    return entry.body;
  }
  try {
    const ingest = await call("/ingest", "POST", 135000);
    assert.equal(ingest.result.chunks, 2);
    assert.equal(ingest.result.source_bytes, 22823);
    expectedSnapshot = ingest.result.snapshot;
    assert.ok(expectedSnapshot);
    assert.ok(ingest.inventory.objects <= 128);
    for (let i = 1; i <= 8; i++) {
      const read = await call("/read/" + i, "GET", 45000);
      assert.equal(read.result.snapshot, expectedSnapshot);
      assert.equal(read.result.valid, 10000);
      assert.equal(read.result.mask_differences, 0);
    }
  } catch (err) {
    failed = err;
  }
  if (transportWait && waitAfterTransportFailure) await new Promise(resolve => setTimeout(resolve, transportWait));
  let cleaned = false;
  for (let attempt = 0; attempt < 2; attempt++) {
    try {
      const cleanup = await call("/cleanup", "POST", 45000);
      assert.equal(cleanup.result.remaining, 0);
      cleaned = true;
      break;
    } catch (err) {
      failed ??= err;
      if (transportWait && waitAfterTransportFailure) await new Promise(resolve => setTimeout(resolve, 45000));
    }
  }
  return { stages, cleaned, error: failed ? String(failed) : null };
}
