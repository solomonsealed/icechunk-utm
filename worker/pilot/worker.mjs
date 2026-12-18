import "./build/wasm_exec.js";
import module from "./build/app.wasm";
import crop from "../../consistency/testdata/copernicus_N70_E023.tif";
import reference from "../../consistency/testdata/copernicus_N70_E023_34.bin";
import { Budget } from "./budget.mjs";

let go, ready, busy = false;
function equalToken(header, secret) {
  if (!secret || typeof header !== "string") return false;
  const expected = "Bearer " + secret;
  let difference = header.length ^ expected.length;
  for (let i = 0; i < expected.length; i++) difference |= (header.charCodeAt(i) || 0) ^ expected.charCodeAt(i);
  return difference === 0;
}

function stage(request, path) {
  if (request.method === "POST" && path === "/ingest") return ["ingest", "ingest"];
  if (request.method === "GET" && /^\/read\/[1-8]$/.test(path)) return ["read", path.slice(1).replace("/", "-")];
  if (request.method === "POST" && path === "/cleanup") return ["cleanup", ""];
  return [];
}

async function startGo() {
  if (go?.exited) ready = undefined;
  const cold = !ready;
  if (!ready) {
    ready = (async () => {
      go = new Go();
      const instance = await WebAssembly.instantiate(module, go.importObject);
      go.run(instance);
      if (typeof globalThis.__goWorkerFetch !== "function") throw new Error("Go pilot did not start");
    })();
    ready.catch(() => { ready = undefined; });
  }
  await ready;
  return cold;
}

export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    if (!equalToken(request.headers.get("authorization"), env.PILOT_TOKEN)) return new Response("Unauthorized", { status: 401 });
    const [kind, slot] = stage(request, url.pathname);
    if (!kind || url.search) return new Response("Not found", { status: 404 });
    const limit = Number(kind === "cleanup" ? env.CLEANUP_DEADLINE : env.PILOT_DEADLINE);
    if (!Number.isSafeInteger(limit) || Date.now() >= limit) return new Response("Pilot expired", { status: 410 });
    if (busy) return new Response("Pilot busy", { status: 409 });
    busy = true;
    let budget;
    try {
      const deadline = Math.min(limit, Date.now() + (kind === "ingest" ? 120000 : 30000));
      budget = new Budget(env.BUCKET, env.PILOT_PREFIX, kind, deadline, env.PILOT_PREFIX + "_pilot/" + slot);
      if (kind === "cleanup") {
        const result = await budget.cleanup();
        return Response.json({ result, budget: budget.counts });
      }
      await budget.claim();
      const cold = await startGo();
      const response = await globalThis.__goWorkerFetch(request, {
        BUCKET: budget, PREFIX: env.PILOT_PREFIX, DEADLINE: String(deadline), COUNTS: budget.counts,
        CROP: new Uint8Array(crop), REFERENCE: new Uint8Array(reference),
      }, ctx);
      if (!response.ok) throw new Error(await response.text());
      const result = await response.json();
      const inventory = kind === "ingest" ? await budget.inventory() : undefined;
      return Response.json({ result, cold_runtime: cold, budget: budget.counts, inventory });
    } catch (err) {
      return Response.json({ error: String(err), budget: budget?.counts }, { status: 400 });
    } finally {
      busy = false;
    }
  },
};
