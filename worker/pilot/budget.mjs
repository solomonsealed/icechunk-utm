// The approved budget is divided across fixed client slots. A receipt in
// R2 claims each ingest/read slot, even when the Worker starts a new isolate.
// Keep the remainder for bucket administration and cleanup.
const KiB = 1024;
export const budgets = Object.freeze({
  ingest: Object.freeze({ a: 44, b: 48, upload: 512 * KiB, download: 512 * KiB }),
  read: Object.freeze({ a: 1, b: 9, upload: 1, download: 192 * KiB }),
  cleanup: Object.freeze({ a: 2, b: 4, upload: 0, download: 0 }),
});
export const MAX_OBJECT = 64 * KiB;
export const MAX_OBJECTS = 128;

export class Budget {
  constructor(bucket, prefix, stage, deadline, receipt = "") {
    if (!/^kvalsund\/v1\/[a-z0-9-]{8,64}\/$/.test(prefix)) throw new Error("invalid pilot prefix");
    this.raw = bucket;
    this.prefix = prefix;
    this.stage = stage;
    this.caps = budgets[stage];
    this.deadline = deadline;
    this.receipt = receipt;
    this.closed = false;
    this.repoPutAt = 0;
    this.counts = { a: 0, b: 0, upload: 0, download: 0, puts: 0, gets: 0, heads: 0, lists: 0, deletes: 0 };
  }

  check(key) {
    if (this.closed || Date.now() >= this.deadline) throw new Error("pilot deadline");
    if (typeof key !== "string" || !key.startsWith(this.prefix)) throw new Error("pilot prefix refused");
  }

  charge(kind, method, bytes = 0, direction) {
    if (this.counts[kind] >= this.caps[kind] || (direction && this.counts[direction] + bytes > this.caps[direction])) {
      throw new Error("pilot budget exhausted");
    }
    this.counts[kind]++;
    this.counts[method]++;
    if (direction) this.counts[direction] += bytes;
  }

  // Include response-body consumption in the deadline of an R2 call.
  // A timeout leaves the attempt charged and stops later operations.
  async withinDeadline(operation) {
    const ms = Math.min(15000, this.deadline - Date.now());
    if (this.closed || ms <= 0) throw new Error("pilot deadline");
    let timer;
    try {
      return await Promise.race([
        operation(),
        new Promise((_, reject) => {
          timer = setTimeout(() => {
            this.closed = true;
            reject(new Error("pilot R2 operation deadline"));
          }, ms);
        }),
      ]);
    } finally {
      clearTimeout(timer);
    }
  }

  async get(key, options = {}) {
    this.check(key);
    if (this.stage === "cleanup") throw new Error("cleanup reads metadata only");
    const range = options?.range;
    const full = range === undefined;
    const remaining = this.caps.download - this.counts.download;
    // Every request, including a provider GetVersion without options, has a
    // concrete bounded range. R2 may shorten past EOF. A full logical read is
    // accepted only if the entire object fits and its body has that size.
    const offset = full ? 0 : range?.offset;
    const length = full ? Math.min(MAX_OBJECT, remaining) : range?.length;
    if (!Number.isSafeInteger(offset) || offset < 0 || !Number.isSafeInteger(length) ||
        length <= 0 || length > MAX_OBJECT || length > remaining) {
      throw new Error("pilot read range or budget refused");
    }
    this.charge("b", "gets", length, "download");
    return this.withinDeadline(async () => {
      const object = await this.raw.get(key, { ...options, range: { offset, length } });
      if (!object || typeof object.arrayBuffer !== "function") {
        this.counts.download -= length;
        return object;
      }
      if (full && object.size > length) throw new Error("pilot refuses a truncated full read");
      const body = await object.arrayBuffer();
      if (body.byteLength > length || (full && body.byteLength !== object.size)) {
        throw new Error("pilot unexpected read length");
      }
      this.counts.download -= length - body.byteLength;
      // cfworker.R2 uses these fields and the ArrayBuffer method.
      return { etag: object.etag, size: object.size, customMetadata: object.customMetadata,
        uploaded: object.uploaded, arrayBuffer: async () => body };
    });
  }

  async head(key) {
    this.check(key);
    this.charge("b", "heads");
    return this.withinDeadline(() => this.raw.head(key));
  }

  async put(key, value, options = {}) {
    this.check(key);
    if (this.stage === "cleanup" || (this.stage === "read" && key !== this.receipt)) {
      throw new Error("pilot write refused");
    }
    if (!(value instanceof Uint8Array) || value.byteLength > MAX_OBJECT) {
      throw new Error("pilot object size refused");
    }
    // Keep attempts on the single mutable repo object at least a second
    // apart. The delay is part of the measured ingest time.
    if (key === this.prefix + "repo") {
      const wait = 1100 - (Date.now() - this.repoPutAt);
      if (wait > 0) await new Promise(resolve => setTimeout(resolve, wait));
      this.check(key);
      this.repoPutAt = Date.now();
    }
    this.charge("a", "puts", value.byteLength, "upload");
    return this.withinDeadline(() => this.raw.put(key, value, { ...options, storageClass: "Standard" }));
  }

  async list(options) {
    this.check(options?.prefix);
    this.charge("a", "lists");
    const result = await this.withinDeadline(() => this.raw.list({ ...options, limit: MAX_OBJECTS }));
    if (result.truncated || result.objects.length > MAX_OBJECTS) throw new Error("pilot object count refused");
    for (const object of result.objects) this.check(object.key);
    return result;
  }

  async delete(keys) {
    if (this.stage !== "cleanup" || !Array.isArray(keys) || this.counts.deletes + keys.length > MAX_OBJECTS) {
      throw new Error("pilot delete refused");
    }
    for (const key of keys) this.check(key);
    this.counts.deletes += keys.length;
    return this.withinDeadline(() => this.raw.delete(keys));
  }

  async claim() {
    const result = await this.put(this.receipt, new Uint8Array([1]), {
      onlyIf: new Headers({ "If-None-Match": "*" }),
    });
    if (!result) throw new Error("pilot slot was already claimed");
  }

  async inventory() {
    const result = await this.list({ prefix: this.prefix });
    const groups = {};
    for (const object of result.objects) {
      const group = object.key.slice(this.prefix.length).split("/")[0];
      const entry = groups[group] ??= { objects: 0, bytes: 0 };
      entry.objects++;
      entry.bytes += object.size;
    }
    return { objects: result.objects.length, bytes: result.objects.reduce((sum, item) => sum + item.size, 0), groups };
  }

  async cleanup() {
    const before = await this.list({ prefix: this.prefix });
    if (before.objects.length) await this.delete(before.objects.map(object => object.key));
    const after = await this.list({ prefix: this.prefix });
    if (after.objects.length) throw new Error("pilot cleanup left objects");
    return { deleted: before.objects.length, remaining: after.objects.length };
  }
}
