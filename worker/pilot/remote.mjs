// Take a previously created, authenticated pilot URL and a private token file.
// One invocation only: a new exclusive log prevents rerunning this matrix.
import { readFile, open } from "node:fs/promises";
import { request } from "node:https";
import { runMatrix } from "./matrix.mjs";

const [endpoint, tokenFile, logFile] = process.argv.slice(2);
if (!endpoint || !tokenFile || !logFile) throw new Error("usage: node remote.mjs <pilot https URL> <private token file> <new result log>");
const base = new URL(endpoint);
if (base.protocol !== "https:" || !/^icechunk-utm-copernicus-pilot-reader\.[a-z0-9-]+\.workers\.dev$/.test(base.hostname)
    || base.port || base.username || base.password || base.pathname !== "/" || base.search || base.hash) {
  throw new Error("refusing a non-pilot Worker URL");
}
const token = (await readFile(tokenFile, "utf8")).trim();
if (!/^[0-9a-f]{64}$/.test(token)) throw new Error("invalid pilot token");
const log = await open(logFile, "wx", 0o600);

// A fresh HTTP/1 connection for each call, with an absolute timeout and no
// redirect following or retry. Only the fixed matrix can select a path.
function send(path, method, timeout) {
  return new Promise((resolve, reject) => {
    const req = request(new URL(path, base), {
      method, agent: false, signal: AbortSignal.timeout(timeout),
      headers: { authorization: "Bearer " + token },
    }, res => {
      const chunks = [];
      let bytes = 0;
      res.on("error", reject);
      res.on("data", chunk => {
        bytes += chunk.length;
        if (bytes > 65536) {
          res.destroy(new Error("pilot response exceeded 64 KiB"));
          return;
        }
        chunks.push(chunk);
      });
      res.on("end", () => resolve(new Response(Buffer.concat(chunks), {status:res.statusCode})));
    });
    req.on("error", reject);
    req.end();
  });
}

try {
  const result = await runMatrix(send, async entry => {
    const line = JSON.stringify(entry);
    await log.write(line + "\n");
    console.log(line);
  });
  await log.write(JSON.stringify({ cleaned:result.cleaned, error:result.error }) + "\n");
  if (result.error || !result.cleaned) process.exitCode = 1;
} finally {
  await log.close();
}
