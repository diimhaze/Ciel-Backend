import assert from "node:assert/strict";
const base = process.argv[2] || "http://127.0.0.1:8789";
if (!["127.0.0.1", "localhost"].includes(new URL(base).hostname) && !process.env.CANVAS_TEST_CODE)
  throw new Error("Set CANVAS_TEST_CODE for a live smoke test.");
const code = process.env.CANVAS_TEST_CODE || "local-test-code";
const id = "canvas_smoke_" + crypto.randomUUID().replaceAll("-", "");
function box(type, data) {
  const b = Buffer.alloc(8 + data.length); b.writeUInt32BE(b.length); b.write(type, 4); data.copy(b, 8); return b;
}
const video = Buffer.concat([
  box("ftyp", Buffer.from("isom\0\0\0\0mp42")),
  box("moov", box("trak", box("mdia", box("hdlr", Buffer.from("        vide"))))),
  box("mdat", Buffer.from([1,2,3,4]))
]);
async function upload(passcode) {
  const f = new FormData();
  f.set("link", "https://ciel.party/open/song/" + id);
  f.set("title", "Canvas smoke test"); f.set("artist", "Test");
  f.set("rights", "yes"); if (passcode) f.set("passcode", passcode);
  f.set("video", new Blob([video], {type:"video/mp4"}), id + ".mp4");
  return fetch(base + "/canvas", {method:"POST", headers:{Origin:"https://canvas.ciel.party"}, body:f});
}
const path = base + "/canvas/song/" + id + ".mp4";
let created = false;
try {
  let r = await upload(); assert.equal(r.status, 200, await r.clone().text()); created = true;
  assert.equal((await r.json()).replaced, false);
  r = await upload(); assert.equal(r.status, 403);
  r = await upload(code); assert.equal(r.status, 200, await r.clone().text()); assert.equal((await r.json()).replaced, true);
  r = await fetch(path, {headers:{Range:"bytes=0-7"}}); assert.equal(r.status, 206, await r.clone().text());
  assert.equal((await r.arrayBuffer()).byteLength, 8);
  r = await fetch(base + "/canvas.json?limit=100"); assert.equal(r.status, 200, await r.clone().text());
  assert.ok((await r.json()).items.some(x => x.id === id));
  console.log("Upload, replacement, range and manifest passed");
} finally {
  if (created) {
    const r = await fetch(path, {method:"DELETE", headers:{Authorization:"Bearer " + code}});
    assert.equal(r.status, 200, await r.text());
    console.log("Test canvas removed");
  }
}
