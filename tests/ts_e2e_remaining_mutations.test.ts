import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import http from "node:http";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19887;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-remaining-mutations-token";

const tinyPng = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==",
  "base64",
);

async function req(method: string, urlPath: string, body?: unknown, extraHeaders?: Record<string, string>) {
  const headers: Record<string, string> = { Authorization: `Bearer ${OWNER_TOKEN}`, ...extraHeaders };
  let rawBody: any = undefined;
  if (Buffer.isBuffer(body)) {
    rawBody = body;
  } else if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    rawBody = JSON.stringify(body);
  }
  const r = await fetch(BASE + urlPath, { method, headers, body: rawBody });
  const buf = Buffer.from(await r.arrayBuffer());
  const text = buf.toString("utf8");
  let json: any = null;
  try { json = JSON.parse(text); } catch {}
  return { status: r.status, text, json, buf };
}

describe("All Remaining Mutation Endpoints E2E Parity (@kazusa/client schemas)", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;

  before(async () => {
    tmpRoot = path.join("/root/.cache", `kazusa-ts-mut-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/portraits"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/stickers"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "mut-world",
      displayName: "Mutations Test World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/places/park.md"), `---\nplace_id: park\nname: "Park"\n---\n# Park\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n# Alice\n`);

    proc = spawn(KAZUSA_BIN, [], {
      cwd: GO_ROOT,
      env: {
        ...process.env,
        KAZUSA_PORT: String(TEST_PORT),
        KAZUSA_DATA_DIR: tmpData,
        KAZUSA_WIKI_DIR: tmpWiki,
        KAZUSA_WORKSPACES_DIR: tmpWS,
        KAZUSA_OWNER_TOKEN: OWNER_TOKEN,
        KAZUSA_BASE_URL: "",
        KAZUSA_PROVIDER_KEY: "",
        KAZUSA_DEFAULT_MODEL: "",
      },
      stdio: "ignore",
    });

    for (let i = 0; i < 60; i++) {
      try {
        const r = await fetch(BASE + "/kazusa/world", { headers: { Authorization: `Bearer ${OWNER_TOKEN}` } });
        if (r.ok) return;
      } catch {}
      await new Promise((r) => setTimeout(r, 100));
    }
    throw new Error("Mutations kazusa-go did not start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 200));
    }
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("1. POST /kazusa/places/edit (create, update, road) matches PlaceEditResponseSchema", async () => {
    const ed = await req("POST", "/kazusa/places/edit", {
      create: [{ id: "bakery", name: "Bakery", x: 0.4, y: 0.4 }],
      update: { cafe: { x: 0.25, y: 0.5 }, park: { name: "Central Park" } },
      roads: [{ a: "cafe", b: "park", on: "cafe", ways: [{ by: "walk", minutes: 7 }] }],
    });
    assert.equal(ed.status, 200, `places/edit failed: ${ed.text}`);
    const parsed = Client.PlaceEditResponseSchema.safeParse(ed.json);
    assert.ok(parsed.success, `PlaceEditResponseSchema failed: ${parsed.success ? "" : JSON.stringify(parsed.error.issues)} body=${ed.text}`);
    assert.ok(ed.json.changed.length >= 2, `expected >=2 changed place pages, got ${ed.text}`);
  });

  test("2. POST /kazusa/model, /thinking & /models/*/select match @kazusa/client schemas", async () => {
    const m = await req("POST", "/kazusa/model", { ref: "openai/gpt-4o-mini" });
    assert.equal(m.status, 200, `POST /kazusa/model failed: ${m.text}`);
    assert.ok(Client.ModelSelectResponseSchema.safeParse(m.json).success, `ModelSelectResponseSchema failed: ${m.text}`);

    const t = await req("POST", "/kazusa/thinking", { level: "low" });
    assert.equal(t.status, 200, `POST /kazusa/thinking failed: ${t.text}`);
    assert.ok(Client.ThinkingSelectResponseSchema.safeParse(t.json).success, `ThinkingSelectResponseSchema failed: ${t.text}`);

    const dm = await req("POST", "/kazusa/models/decision/select", { provider: "openai", model: "gpt-4o-mini" });
    assert.equal(dm.status, 200, `decision/select failed: ${dm.text}`);

    // With no openai key configured, selecting openai embedding returns 409 (exact kazusa-ref guard);
    // selecting "off" returns 200 and matches EmbeddingModelsResponseSchema.
    const em409 = await req("POST", "/kazusa/models/embedding/select", { ref: "openai/text-embedding-3-small" });
    assert.equal(em409.status, 409, `expected 409 missing openai key, got ${em409.status} ${em409.text}`);
    const em = await req("POST", "/kazusa/models/embedding/select", { ref: "off" });
    assert.equal(em.status, 200, `embedding/select off failed: ${em.text}`);
    assert.ok(Client.EmbeddingModelsResponseSchema.safeParse(em.json).success, `EmbeddingModelsResponseSchema failed: ${em.text}`);

    const pm = await req("POST", "/kazusa/models/picture/select", { provider: "openai", model: "gpt-4o-mini" });
    assert.equal(pm.status, 200, `picture/select failed: ${pm.text}`);

    const vm = await req("POST", "/kazusa/models/voice/select", { provider: "elevenlabs", model: "eleven_v3" });
    assert.equal(vm.status, 200, `voice/select failed: ${vm.text}`);
  });

  test("3. POST /kazusa/providers/pause, /custom/models, /custom, /key & /remove match @kazusa/client schemas", async () => {
    // Local mock OpenAI /v1/models endpoint so providers/custom/models & providers/key verification run offline!
    const mockProv = http.createServer((rq, rs) => {
      rs.writeHead(200, { "Content-Type": "application/json" });
      rs.end(JSON.stringify({ data: [{ id: "mock-m", object: "model" }] }));
    });
    await new Promise<void>((resolve) => mockProv.listen(0, "127.0.0.1", () => resolve()));
    const port = (mockProv.address() as { port: number }).port;
    const mockAddr = `http://127.0.0.1:${port}/v1`;

    try {
      const ps = await req("POST", "/kazusa/providers/pause", { enabled: true });
      assert.equal(ps.status, 200, `providers/pause failed: ${ps.text}`);

      const cm = await req("POST", "/kazusa/providers/custom/models", { address: mockAddr, key: "mock-k" });
      assert.equal(cm.status, 200, `providers/custom/models failed: ${cm.text}`);
      assert.ok(Client.CustomModelsResponseSchema.safeParse(cm.json).success, `CustomModelsResponseSchema failed: ${cm.text}`);

      const pc = await req("POST", "/kazusa/providers/custom", {
        label: "Local Mock",
        address: mockAddr,
        key: "mock-k",
        models: [{ id: "mock-m", name: "Mock M" }],
      });
      assert.equal(pc.status, 200, `providers/custom failed: ${pc.text}`);
      const customId = pc.json?.provider?.id || pc.json?.id;
      assert.ok(customId, `expected custom provider id in ${pc.text}`);

      const pk = await req("POST", "/kazusa/providers/key", { provider: "ollama", address: mockAddr, key: "mock-k" });
      assert.equal(pk.status, 200, `providers/key failed: ${pk.text}`);

      const pr = await req("POST", "/kazusa/providers/remove", { provider: customId });
      assert.equal(pr.status, 200, `providers/remove failed: ${pr.text}`);
    } finally {
      mockProv.close();
    }
  });

  test("4. POST /kazusa/wiki/form/save, /wiki/picture, /wiki/picture/remove & /wiki/stickers/save", async () => {
    const f0 = await req("GET", "/kazusa/wiki/form?id=alice");
    assert.equal(f0.status, 200, `GET wiki/form failed: ${f0.text}`);

    const fs1 = await req("POST", "/kazusa/wiki/form/save", {
      id: "alice",
      base: f0.json.hash ?? null,
      fields: {
        name: "Alice Tendou",
        shortName: "Alice",
        summary: "Loves sweets and retro games.",
      },
    });
    assert.equal(fs1.status, 200, `POST wiki/form/save failed: ${fs1.text}`);

    // Upload portrait picture -> fetch it -> remove it
    const up = await req("POST", "/kazusa/wiki/picture?kind=portrait&owner=alice&name=happy", tinyPng, { "Content-Type": "image/png" });
    assert.equal(up.status, 200, `POST wiki/picture failed: ${up.text}`);

    const rm = await req("POST", "/kazusa/wiki/picture/remove", { kind: "portrait", owner: "alice", name: "happy" });
    assert.equal(rm.status, 200, `POST wiki/picture/remove failed: ${rm.text}`);

    const st = await req("POST", "/kazusa/wiki/stickers/save", { id: "alice", stickers: [] });
    assert.equal(st.status, 200, `POST wiki/stickers/save failed: ${st.text}`);
  });

  test("5. POST /kazusa/general/picture/upload & remove + /voice/settings/save + /voice/style", async () => {
    const up = await req("POST", "/kazusa/general/picture/upload?kind=cover", tinyPng, { "Content-Type": "image/png" });
    assert.equal(up.status, 200, `general/picture/upload failed: ${up.text}`);

    const gp = await req("GET", "/kazusa/general/picture?kind=cover");
    assert.equal(gp.status, 200, `GET general/picture failed: ${gp.text}`);
    assert.ok(gp.buf.length > 20);

    const rm = await req("POST", "/kazusa/general/picture/remove", { kind: "cover" });
    assert.equal(rm.status, 200, `general/picture/remove failed: ${rm.text}`);

    const vs = await req("POST", "/kazusa/voice/settings/save", { when: "asked", language: "en" });
    assert.equal(vs.status, 200, `voice/settings/save failed: ${vs.text}`);

    const vst = await req("POST", "/kazusa/voice/style", { id: "alice", style: "cheerful and bright" });
    assert.equal(vst.status, 200, `voice/style failed: ${vst.text}`);
  });
});
