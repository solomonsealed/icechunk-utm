// Entry point of the update service, the part that can't be Go. It starts the
// Go WebAssembly module on first use (Workers forbid the randomness and timers
// the Go runtime needs at startup in global scope), passes /jobs requests to
// it, and hands it the queue's deliveries one at a time. The start-up and
// restart logic is the exporter's (icechunk-go-example).
import "./build/wasm_exec.js";
import goModule from "./build/app.wasm";

let go, ready;

function startGo() {
  // A Go fatal error, such as running out of memory, ends the program but not
  // the isolate, and every later call would fail on the dead runtime. A kill
  // by the CPU limit is worse: it stops Go halfway through something, and what
  // Go does when next called varies, from exiting to hanging for good.
  // JavaScript runs one thing at a time, so Go can't be running as a handler
  // starts: if it looks as though it is, that is where it was stopped.
  if (go?.exited || go?.entered > 0) ready = undefined;
  if (!ready) {
    ready = (async () => {
      go = new Go();
      const resume = go._resume;
      go.entered = 0;
      go._resume = function () {
        this.entered++;
        resume.call(this);
        this.entered--;
      };
      const instance = await WebAssembly.instantiate(goModule, go.importObject);
      // Runs main() until it blocks inside cfworker.Serve.
      go.run(instance);
      if (typeof globalThis.__goWorkerFetch !== "function") {
        throw new Error("the Go program did not call cfworker.Serve");
      }
    })();
    ready.catch(() => {
      ready = undefined;
    });
  }
  return ready;
}

async function callGo(request, env, ctx) {
  await startGo();
  return globalThis.__goWorkerFetch(request, env, ctx);
}

export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    // /run and /dead are for the queue only.
    const routes = ["/jobs", "/cell", "/diag/rate"];
    if (!routes.includes(url.pathname) && !url.pathname.startsWith("/jobs/")) {
      return new Response("Not found", { status: 404 });
    }
    return callGo(request, env, ctx);
  },

  // max_batch_size is 1, but a batch is handled in order whatever its size.
  // Go answers 200 to drop a message (done, or never runnable) and 503 to
  // have it delivered again after Retry-After seconds. A delivery that dies
  // with the isolate is delivered again by the queue anyway.
  async queue(batch, env, ctx) {
    const path = batch.queue === env.DEAD_QUEUE ? "/dead" : "/run";
    for (const message of batch.messages) {
      const body = JSON.stringify({ job: message.body, attempts: message.attempts });
      try {
        const response = await callGo(new Request("https://queue.internal" + path, { method: "POST", body }), env, ctx);
        if (response.ok) {
          message.ack();
          continue;
        }
        const delaySeconds = Number(response.headers.get("retry-after")) || 10;
        console.error(`job ${message.body?.id} (${batch.queue}), attempt ${message.attempts}: ${response.status}: ${await response.text()}`);
        message.retry({ delaySeconds });
      } catch (err) {
        console.error(`job ${message.body?.id} (${batch.queue}), attempt ${message.attempts}:`, err);
        message.retry({ delaySeconds: 10 });
      }
    }
  },
};
