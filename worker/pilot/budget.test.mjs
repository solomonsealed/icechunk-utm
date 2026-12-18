import assert from "node:assert/strict";
import test from "node:test";
import { Budget, MAX_OBJECT } from "./budget.mjs";
import { runMatrix } from "./matrix.mjs";

const prefix = "kvalsund/v1/local-test/";
const key = prefix + "repo";
const future = () => Date.now()+30000;

test("bounds full reads before dispatch and refuses incomplete result", async () => {
  let received, bodies = 0;
  const raw = { async get(_key, opts) {
    received = opts.range;
    return { size: MAX_OBJECT+1, async arrayBuffer() { bodies++; return new ArrayBuffer(1); } };
  }};
  const budget = new Budget(raw,prefix,"read",future(),prefix+"_pilot/read-1");
  await assert.rejects(budget.get(key), /truncated full read/);
  assert.deepEqual(received,{offset:0,length:MAX_OBJECT});
  assert.equal(bodies,0);
  assert.equal(budget.counts.download,MAX_OBJECT);
  await assert.rejects(budget.get(key,{range:{offset:0,length:MAX_OBJECT+1}}),/refused/);
  assert.equal(budget.counts.b,1);
});

test("charges each actual attempt including failed calls and refuses at cap", async () => {
  let heads=0;
  const raw={ async head() { heads++; throw new Error("simulated transient failure"); } };
  const budget=new Budget(raw,prefix,"read",future());
  for (let i=0;i<9;i++) await assert.rejects(budget.head(key),/simulated/);
  await assert.rejects(budget.head(key),/budget/);
  assert.equal(heads,9);
  assert.equal(budget.counts.b,9);
});

test("prefix, deadline, write size and read-only stage are refused before dispatch",async()=>{
  let writes=0;
  const raw={async put(){writes++;return {};}};
  const receipt=prefix+"_pilot/read-1";
  const budget=new Budget(raw,prefix,"read",future(),receipt);
  await assert.rejects(budget.put(key,new Uint8Array([1])),/write refused/);
  await assert.rejects(budget.put("another/repo",new Uint8Array([1])),/prefix/);
  await assert.rejects(budget.put(receipt,new Uint8Array(MAX_OBJECT+1)),/size/);
  await budget.claim();
  await assert.rejects(budget.claim(),/budget/);
  assert.equal(writes,1);
  const expired=new Budget(raw,prefix,"ingest",Date.now()-1);
  await assert.rejects(expired.put(key,new Uint8Array([1])),/deadline/);
  assert.equal(writes,1);
});

test("cleans only exact prefix, and rejects truncated inventory",async()=>{
  let deletes=0;
  const raw={async list(){return {truncated:true,objects:[]};},async delete(){deletes++;}};
  const budget=new Budget(raw,prefix,"cleanup",future());
  await assert.rejects(budget.cleanup(),/object count/);
  await assert.rejects(budget.delete(["external/key"]),/prefix/);
  assert.equal(deletes,0);
});

test("failed matrix stops reading and bounds cleanup retry", async () => {
  const calls = [];
  let cleanupAttempts = 0;
  const send = async (path) => {
    calls.push(path);
    if (path === "/ingest") {
      return Response.json({result:{chunks:2,source_bytes:22823,snapshot:"test"},inventory:{objects:19}});
    }
    if (path === "/read/1") return Response.json({error:"failed read"},{status:400});
    if (path === "/cleanup" && ++cleanupAttempts === 1) return new Response("temporary error",{status:503});
    if (path === "/cleanup") return Response.json({result:{remaining:0}});
    throw new Error("unexpected request");
  };
  const result = await runMatrix(send, () => {}, {waitAfterTransportFailure:false});
  assert.deepEqual(calls,["/ingest","/read/1","/cleanup","/cleanup"]);
  assert.equal(result.cleaned,true);
  assert.match(result.error,/failed read/);
});
