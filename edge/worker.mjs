import { DurableObject } from "cloudflare:workers";

const MAX = 10 * 1024 * 1024;
const CHUNK = 1024 * 1024;
const ORIGIN = "https://canvas.ciel.party";
const FALLBACK_ORIGIN = "https://ciel-canvas.dimmhaze.workers.dev";
const allowedOrigin = origin => origin === ORIGIN || origin === FALLBACK_ORIGIN;
const PUBLIC = "https://listen.ciel.party";
const KINDS = new Set(["song", "artist", "album", "playlist"]);
const ID = /^[A-Za-z0-9_-]{1,128}$/;
const SHARDS = 16;
const enc = new TextEncoder();

export function targetFromLink(link) {
  let u;
  try { u = new URL(link.trim()); } catch { return null; }
  if (!["http:", "https:"].includes(u.protocol) || u.username || u.password || u.port) return null;
  const host = u.hostname.replace(/^www\./, "");
  const p = u.pathname.split("/").filter(Boolean);
  const pick = (kind, id) => KINDS.has(kind) && ID.test(id || "") ? { kind, id } : null;
  if (host === "youtu.be") return p[0]?.length === 11 ? pick("song", p[0]) : null;
  if (!["ciel.party", "music.youtube.com", "youtube.com", "m.youtube.com"].includes(host)) return null;
  if (p[0] === "watch") { const id = u.searchParams.get("v"); return id?.length === 11 ? pick("song", id) : null; }
  if (p[0] === "playlist") return pick("playlist", u.searchParams.get("list"));
  if (p[0] === "channel") return pick("artist", p[1]);
  if (p[0] === "open") return pick(p[1], p[2]);
  if (p[0] === "browse" && p[1]) {
    if (p[1].startsWith("MPRE")) return pick("album", p[1]);
    if (p[1].startsWith("UC")) return pick("artist", p[1]);
    if (p[1].startsWith("VL")) return pick("playlist", p[1].slice(2));
  }
  return null;
}

function boxes(bytes, visit) {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  let pos = 0;
  while (pos < bytes.length) {
    if (bytes.length - pos < 8) return false;
    let size = view.getUint32(pos), header = 8;
    if (size === 0) size = bytes.length - pos;
    else if (size === 1) {
      if (bytes.length - pos < 16) return false;
      const n = view.getBigUint64(pos + 8);
      if (n > BigInt(bytes.length - pos)) return false;
      size = Number(n); header = 16;
    }
    if (size < header || size > bytes.length - pos) return false;
    const type = String.fromCharCode(...bytes.subarray(pos + 4, pos + 8));
    if (visit(type, bytes.subarray(pos + header, pos + size)) === false) return false;
    pos += size;
  }
  return true;
}

export function isVideoMP4(bytes) {
  let brand = false, movie = false, media = false, video = false;
  const brands = new Set(["isom","iso2","iso3","iso4","iso5","iso6","iso7","iso8","iso9","mp41","mp42","avc1","M4V "]);
  const str = b => String.fromCharCode(...b);
  const ok = boxes(bytes, (type, body) => {
    if (type === "ftyp") {
      if (body.length < 8 || body.length % 4) return false;
      for (let i = 0; i < body.length; i += 4) if (i !== 4 && brands.has(str(body.subarray(i, i + 4)))) brand = true;
    }
    if (type === "mdat") media = body.length > 0;
    if (type === "moov") {
      movie = true;
      return boxes(body, (t, b) => t !== "trak" || boxes(b, (t, b) =>
        t !== "mdia" || boxes(b, (t, b) => {
          if (t === "hdlr" && b.length >= 12 && str(b.subarray(8, 12)) === "vide") video = true;
        })));
    }
  });
  return ok && brand && movie && media && video;
}

function shard(key) {
  let h = 2166136261;
  for (const c of key) h = Math.imul(h ^ c.charCodeAt(0), 16777619);
  return (h >>> 0) % SHARDS;
}
function stub(env, n) { return env.CANVAS.getByName("canvas-" + n); }
function json(data, status = 200) {
  return Response.json(data, { status, headers: { "Cache-Control": "no-store" } });
}
function cors(response, uploadOrigin = null) {
  const h = new Headers(response.headers);
  h.set("Access-Control-Allow-Origin", uploadOrigin || "*");
  h.set("Access-Control-Allow-Methods", uploadOrigin ? "POST, OPTIONS" : "GET, HEAD, OPTIONS");
  h.set("Access-Control-Allow-Headers", uploadOrigin ? "Content-Type" : "Range, If-None-Match");
  h.set("Access-Control-Expose-Headers", "ETag, Content-Range, Accept-Ranges");
  if (uploadOrigin) h.append("Vary", "Origin");
  return new Response(response.body, { status: response.status, headers: h });
}
async function readLimited(request, max) {
  if (Number(request.headers.get("Content-Length")) > max) throw new RangeError();
  const reader = request.body?.getReader();
  if (!reader) return new Uint8Array();
  const chunks = []; let size = 0;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    size += value.length;
    if (size > max) { await reader.cancel(); throw new RangeError(); }
    chunks.push(value);
  }
  const out = new Uint8Array(size); let pos = 0;
  for (const c of chunks) { out.set(c, pos); pos += c.length; }
  return out;
}
async function matchesCode(input, secret) {
  if (!secret || !input) return false;
  const a = new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode(input)));
  const b = new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode(secret)));
  let diff = 0; for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}
function validText(s) { return [...s].length <= 300 && enc.encode(s).length <= 600 && !/[\0\r\n]/.test(s); }
function item(row) {
  const [kind, id] = row.key.split("/");
  return { kind, id, title: row.title, song: ["song","playlist"].includes(kind) ? row.title : "",
    artist: kind === "artist" && !row.artist ? row.title : row.artist,
    album: kind === "album" ? row.title : "", url: PUBLIC + "/canvas/" + kind + "/" + id + ".mp4" };
}

export class CanvasShard extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    const sql = ctx.storage.sql;
    sql.exec("CREATE TABLE IF NOT EXISTS entries (key TEXT PRIMARY KEY, title TEXT NOT NULL, artist TEXT NOT NULL, size INTEGER NOT NULL, etag TEXT NOT NULL)");
    sql.exec("CREATE TABLE IF NOT EXISTS chunks (key TEXT NOT NULL, n INTEGER NOT NULL, data BLOB NOT NULL, PRIMARY KEY(key,n))");
    sql.exec("CREATE TABLE IF NOT EXISTS rates (key TEXT PRIMARY KEY, start INTEGER NOT NULL, count INTEGER NOT NULL)");
  }
  allowRate(key, limit) {
    return this.ctx.storage.transactionSync(() => {
      const sql = this.ctx.storage.sql, now = Date.now();
      sql.exec("DELETE FROM rates WHERE start <= ?", now - 60000);
      const row = sql.exec("SELECT count FROM rates WHERE key = ?", key).toArray()[0];
      if (row && row.count >= limit) return false;
      sql.exec("INSERT INTO rates VALUES (?, ?, 1) ON CONFLICT(key) DO UPDATE SET count = count + 1", key, now);
      return true;
    });
  }
  write(key, title, artist, buffer, replace) {
    const bytes = new Uint8Array(buffer);
    if (bytes.length > MAX || !isVideoMP4(bytes)) throw new Error("Invalid video");
    return this.ctx.storage.transactionSync(() => {
      const sql = this.ctx.storage.sql;
      const exists = sql.exec("SELECT key FROM entries WHERE key = ?", key).toArray().length > 0;
      if (exists && !replace) return { conflict: true };
      sql.exec("DELETE FROM chunks WHERE key = ?", key);
      for (let i = 0; i < bytes.length; i += CHUNK)
        sql.exec("INSERT INTO chunks VALUES (?, ?, ?)", key, i / CHUNK, bytes.slice(i, i + CHUNK).buffer);
      sql.exec("INSERT OR REPLACE INTO entries VALUES (?, ?, ?, ?, ?)", key, title, artist, bytes.length, crypto.randomUUID());
      return { replaced: exists };
    });
  }
  list(after, limit) {
    return this.ctx.storage.sql.exec("SELECT key, title, artist FROM entries WHERE key > ? ORDER BY key LIMIT ?", after, limit).toArray();
  }
  remove(key) {
    return this.ctx.storage.transactionSync(() => {
      const sql = this.ctx.storage.sql;
      const exists = sql.exec("SELECT key FROM entries WHERE key = ?", key).toArray().length > 0;
      sql.exec("DELETE FROM chunks WHERE key = ?", key);
      sql.exec("DELETE FROM entries WHERE key = ?", key);
      return exists;
    });
  }
  read(key, range, noneMatch, head) {
    const sql = this.ctx.storage.sql;
    const row = sql.exec("SELECT * FROM entries WHERE key = ?", key).toArray()[0];
    if (!row) return { status: 404 };
    const etag = '"' + row.etag + '"';
    if (noneMatch === etag || noneMatch === "*") return { status: 304, etag };
    let start = 0, end = row.size - 1, status = 200;
    if (range && !head) {
      const m = /^bytes=(\d*)-(\d*)$/.exec(range);
      if (!m || (!m[1] && !m[2])) return { status: 416, size: row.size };
      if (!m[1]) start = Math.max(0, row.size - Number(m[2]));
      else { start = Number(m[1]); if (m[2]) end = Math.min(end, Number(m[2])); }
      if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end) || start > end || start >= row.size)
        return { status: 416, size: row.size };
      status = 206;
    }
    const result = { status, etag, size: row.size, start, end };
    if (!head) {
      const out = new Uint8Array(end - start + 1);
      const first = Math.floor(start / CHUNK), last = Math.floor(end / CHUNK);
      for (const chunk of sql.exec("SELECT n, data FROM chunks WHERE key = ? AND n BETWEEN ? AND ? ORDER BY n", key, first, last)) {
        const data = new Uint8Array(chunk.data);
        const from = Math.max(start, chunk.n * CHUNK), to = Math.min(end + 1, (chunk.n + 1) * CHUNK);
        out.set(data.subarray(from - chunk.n * CHUNK, to - chunk.n * CHUNK), from - start);
      }
      result.data = out.buffer;
    }
    return result;
  }
}

async function rate(request, env, type, limit) {
  const ip = request.headers.get("CF-Connecting-IP") || "unknown";
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode(ip)));
  const hash = [...digest].map(b => b.toString(16).padStart(2, "0")).join("");
  return await stub(env, shard(hash)).allowRate(type + ":" + hash, limit);
}
async function upload(request, env) {
  const origin = request.headers.get("Origin");
  if (origin && !allowedOrigin(origin)) return json({ error: "Origin is not allowed." }, 403);
  if (request.method === "OPTIONS") return new Response(null, { status: 204 });
  if (request.method !== "POST") return json({ error: "Method not allowed." }, 405);
  if (!await rate(request, env, "upload", 6)) return json({ error: "Too many uploads. Try again later." }, 429);
  let body;
  try {
    const bytes = await readLimited(request, MAX + 65536);
    body = await new Response(bytes, { headers: { "Content-Type": request.headers.get("Content-Type") || "" } }).formData();
  } catch (e) {
    return json({ error: e instanceof RangeError ? "Video exceeds 10 MB." : "Invalid multipart upload." }, e instanceof RangeError ? 413 : 400);
  }
  const allowed = new Set(["link","title","artist","rights","passcode","video"]);
  const seen = new Set();
  for (const [name] of body) {
    if (!allowed.has(name) || seen.has(name)) return json({ error: "Invalid upload fields." }, 400);
    seen.add(name);
  }
  const text = name => typeof body.get(name) === "string" ? body.get(name).trim() : "";
  const target = targetFromLink(text("link")), file = body.get("video");
  const title = text("title"), artist = text("artist");
  if (!target) return json({ error: "Invalid music link." }, 422);
  if (text("rights") !== "yes") return json({ error: "Confirm your right to share this video." }, 422);
  if (!validText(title) || !validText(artist)) return json({ error: "Invalid title or artist." }, 422);
  if (!file || typeof file.arrayBuffer !== "function" || file.size > MAX)
    return json({ error: "Choose an MP4 up to 10 MB." }, 422);
  const bytes = await file.arrayBuffer();
  if (!isVideoMP4(new Uint8Array(bytes))) return json({ error: "Upload a valid MP4 with a video track." }, 422);
  const replace = await matchesCode(text("passcode"), env.CANVAS_MAINTAINER_CODE);
  const key = target.kind + "/" + target.id;
  const result = await stub(env, shard(key)).write(key, title, artist, bytes, replace);
  if (result.conflict) return json({ error: "A valid maintainer code is required to replace a canvas." }, 403);
  return json({ replaced: result.replaced, ...target, url: PUBLIC + "/canvas/" + key + ".mp4" });
}
async function manifest(request, env) {
  if (!await rate(request, env, "manifest", 60)) return json({ error: "Too many requests." }, 429);
  const u = new URL(request.url), limit = Number(u.searchParams.get("limit") || 100);
  if (!Number.isInteger(limit) || limit < 1 || limit > 100) return json({ error: "Invalid limit." }, 400);
  let n = 0, after = "";
  const cursor = u.searchParams.get("cursor");
  if (cursor) {
    try { const c = JSON.parse(atob(cursor)); n = c[0]; after = c[1]; } catch { return json({ error: "Invalid cursor." }, 400); }
    if (!Number.isInteger(n) || n < 0 || n >= SHARDS || typeof after !== "string" || after.length > 140)
      return json({ error: "Invalid cursor." }, 400);
  }
  const items = [];
  for (; n < SHARDS; n++, after = "") {
    const rows = await stub(env, n).list(after, limit - items.length + 1);
    const take = Math.min(rows.length, limit - items.length);
    for (const row of rows.slice(0, take)) items.push(item(row));
    if (rows.length > take) return json({ items, next_cursor: btoa(JSON.stringify([n, rows[take - 1]?.key || after])) });
    if (items.length === limit && n + 1 < SHARDS)
      return json({ items, next_cursor: btoa(JSON.stringify([n + 1, ""])) });
  }
  return json({ items });
}
async function video(request, env, path) {
  const m = /^\/canvas\/(song|artist|album|playlist)\/([A-Za-z0-9_-]{1,128})\.mp4$/.exec(path);
  if (!m) return new Response(null, { status: 404 });
  const key = m[1] + "/" + m[2];
  if (request.method === "DELETE") {
    if (!await rate(request, env, "delete", 6)) return json({ error: "Too many requests." }, 429);
    const auth = request.headers.get("Authorization") || "";
    const code = auth.startsWith("Bearer ") ? auth.slice(7) : "";
    if (!await matchesCode(code, env.CANVAS_MAINTAINER_CODE)) return json({ error: "Maintainer code required." }, 403);
    const removed = await stub(env, shard(key)).remove(key);
    return json({ removed }, removed ? 200 : 404);
  }
  const r = await stub(env, shard(key)).read(key, request.headers.get("Range") || "",
    request.headers.get("If-None-Match") || "", request.method === "HEAD");
  const headers = new Headers({ "Content-Type": "video/mp4", "Accept-Ranges": "bytes", "Cache-Control": "public, max-age=60" });
  if (r.etag) headers.set("ETag", r.etag);
  if (r.status === 416) headers.set("Content-Range", "bytes */" + r.size);
  if (r.status === 200 || r.status === 206) {
    headers.set("Content-Length", String(r.end - r.start + 1));
    if (r.status === 206) headers.set("Content-Range", `bytes ${r.start}-${r.end}/${r.size}`);
  }
  return new Response(r.data || null, { status: r.status, headers });
}

export default {
  async fetch(request, env) {
    const u = new URL(request.url);
    const isUpload = u.pathname === "/canvas";
    const isRead = u.pathname === "/canvas.json" || u.pathname.startsWith("/canvas/");
    if (!isUpload && !isRead) {
      const upstream = new URL(env.UPSTREAM);
      u.protocol = upstream.protocol; u.host = upstream.host;
      return fetch(new Request(u, request));
    }
    try {
      let response;
      if (isUpload) response = await upload(request, env);
      else if (request.method === "OPTIONS") response = new Response(null, { status: 204 });
      else if (!["GET", "HEAD"].includes(request.method) && !(request.method === "DELETE" && u.pathname.startsWith("/canvas/")))
        response = json({ error: "Method not allowed." }, 405);
      else if (u.pathname === "/canvas.json") response = await manifest(request, env);
      else response = await video(request, env, u.pathname);
      const origin = request.headers.get("Origin");
      return cors(response, isUpload ? (allowedOrigin(origin) ? origin : ORIGIN) : null);
    } catch (e) {
      console.error("Canvas request failed", e instanceof Error ? e.message : "unknown error");
      return cors(json({ error: "Canvas is temporarily unavailable." }, 503), isUpload ? ORIGIN : null);
    }
  },
};
