import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19882;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-wave3-token";

async function req(method: string, urlPath: string, body?: unknown) {
  const headers: Record<string, string> = { Authorization: `Bearer ${OWNER_TOKEN}` };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(BASE + urlPath, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const buf = Buffer.from(await r.arrayBuffer());
  const text = buf.toString("utf8");
  let json: any = null;
  try { json = JSON.parse(text); } catch {}
  return { status: r.status, text, json, buf, contentType: r.headers.get("content-type") || "" };
}

describe("Wave 3 E2E Parity: Location, Map Edit, Desires, Stats, Scene, Context Settings, Timeline & Milestones", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;

  before(async () => {
    tmpRoot = path.join("/root/.cache", `kazusa-ts-w3-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpBackdrops = path.join(tmpRoot, "world/shared/backdrops/cafe_bg");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(tmpBackdrops, { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/portraits"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/stickers"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "wave3-world",
      displayName: "Wave 3 Test World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n# Alice\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\nbackdrop: cafe_bg\nconnections:\n  - to: library\n    minutes: 5\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/places/library.md"), `---\nplace_id: library\nname: "Library"\n---\n# Library\n`);

    // Minimal valid WebP/PNG bytes for portrait, backdrop, sticker
    const tinyPng = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==", "base64");
    fs.writeFileSync(path.join(tmpWS, "alice/portraits/neutral.png"), tinyPng);
    fs.writeFileSync(path.join(tmpWS, "alice/stickers/wave.png"), tinyPng);
    fs.writeFileSync(path.join(tmpBackdrops, "day.png"), tinyPng);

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
    throw new Error("Wave 3 kazusa-go did not start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 200));
    }
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("location/http.test.ts: places, locations, watching-move 409, play-move 200 & unknown-place 400", async () => {
    const pl = await req("GET", "/kazusa/places");
    assert.equal(pl.status, 200);
    assert.ok(Client.PlacesResponseSchema.safeParse(pl.json).success, `PlacesResponseSchema failed: ${pl.text}`);

    const locs = await req("GET", "/kazusa/locations");
    assert.equal(locs.status, 200);
    assert.ok(Client.LocationsResponseSchema.safeParse(locs.json).success, `LocationsResponseSchema failed: ${locs.text}`);

    // While watching, POST /kazusa/move must refuse (409)
    const mvWatch = await req("POST", "/kazusa/move", { placeId: "library" });
    assert.equal(mvWatch.status, 409, `expected 409 while watching, got ${mvWatch.status}: ${mvWatch.text}`);

    // Play as alice -> move to unknown place 400 -> move to library 200
    assert.equal((await req("POST", "/kazusa/player", { characterId: "alice" })).status, 200);
    const mvBad = await req("POST", "/kazusa/move", { placeId: "nowhere" });
    assert.equal(mvBad.status, 400, `expected 400 for unknown place, got ${mvBad.status}: ${mvBad.text}`);

    const mvOk = await req("POST", "/kazusa/move", { placeId: "library" });
    assert.equal(mvOk.status, 200, `move to library failed: ${mvOk.text}`);
    assert.ok(Client.MoveResponseSchema.safeParse(mvOk.json).success, `MoveResponseSchema failed: ${mvOk.text}`);
    assert.equal(mvOk.json.record.placeId, "library");

    assert.equal((await req("POST", "/kazusa/player/release", { characterId: "alice" })).status, 200);
  });

  test("stats/http.ts: GET stats, POST stats/catalog + stale 409, POST stats/set", async () => {
    const s0 = await req("GET", "/kazusa/stats");
    assert.equal(s0.status, 200);
    assert.ok(Client.StatsResponseSchema.safeParse(s0.json).success, `StatsResponseSchema failed: ${s0.text}`);

    const cat = [
      {
        name: "energy",
        description: "stamina",
        on: "character",
        shown: "everyone",
        changedBy: "character",
        kind: "number",
        min: 0,
        max: 10,
        initial: 5,
        bands: [{ name: "tired", min: 0 }, { name: "fresh", min: 6 }],
      },
    ];
    const saved = await req("POST", "/kazusa/stats/catalog", { catalog: cat, base: s0.json.revision });
    assert.equal(saved.status, 200, `save catalog failed: ${saved.text}`);
    assert.ok(Client.StatsResponseSchema.safeParse(saved.json).success, `StatsResponseSchema after save failed: ${saved.text}`);

    const stale = await req("POST", "/kazusa/stats/catalog", { catalog: [], base: "stale-rev" });
    assert.equal(stale.status, 409, `expected 409 on stale stats revision, got ${stale.status}`);

    const setRes = await req("POST", "/kazusa/stats/set", { subject: "alice", name: "energy", value: 8 });
    assert.equal(setRes.status, 200, `stats/set failed: ${setRes.text}`);
    assert.equal(setRes.json.records.alice?.own?.energy?.value, 8);
  });

  test("scene/http.ts + stickers: portraits, portrait image, backdrop image, sticker image & 400/404 guards", async () => {
    assert.equal((await req("GET", "/kazusa/portraits")).status, 400);
    assert.equal((await req("GET", "/kazusa/portraits?id=nobody")).status, 404);

    const ps = await req("GET", "/kazusa/portraits?id=alice");
    assert.equal(ps.status, 200, `portraits alice failed: ${ps.text}`);
    assert.ok(Client.PortraitsResponseSchema.safeParse(ps.json).success, `PortraitsResponseSchema failed: ${ps.text}`);

    const pImg = await req("GET", "/kazusa/portrait?id=alice&name=neutral");
    assert.equal(pImg.status, 200);
    assert.ok(pImg.buf.length > 20);
    assert.equal((await req("GET", "/kazusa/portrait?id=alice&name=missing")).status, 404);

    const bImg = await req("GET", "/kazusa/backdrop?set=cafe_bg&name=day");
    assert.equal(bImg.status, 200, `backdrop failed: ${bImg.text}`);
    assert.ok(bImg.buf.length > 20);
    assert.equal((await req("GET", "/kazusa/backdrop?set=cafe_bg&name=missing")).status, 404);

    const stImg = await req("GET", "/kazusa/sticker?id=alice&name=wave");
    assert.equal(stImg.status, 200, `sticker failed: ${stImg.text}`);
    assert.ok(stImg.buf.length > 20);
  });

  test("context-engine/http.test.ts + desires + timeline + milestones + machine match @kazusa/client schemas", async () => {
    const cs0 = await req("GET", "/kazusa/context/settings");
    assert.equal(cs0.status, 200);
    assert.ok(Client.ContextSettingsResponseSchema.safeParse(cs0.json).success, `ContextSettingsResponseSchema failed: ${cs0.text}`);

    const csWorld = await req("POST", "/kazusa/context/settings/save", { overrides: { maxContextTokens: 96000 } });
    assert.equal(csWorld.status, 200, `context settings world save failed: ${csWorld.text}`);
    const csAlice = await req("POST", "/kazusa/context/settings/save", { agentId: "alice", overrides: { onYourMindTokens: 3000 } });
    assert.equal(csAlice.status, 200, `context settings agent save failed: ${csAlice.text}`);
    const csCheck = await req("GET", "/kazusa/context/settings?agentId=alice");
    assert.equal(csCheck.status, 200);
    assert.ok(Client.ContextSettingsResponseSchema.safeParse(csCheck.json).success);
    assert.equal(csCheck.json.effective.maxContextTokens, 96000);
    assert.equal(csCheck.json.effective.onYourMindTokens, 3000);

    const des = await req("GET", "/kazusa/desires");
    assert.equal(des.status, 200);
    assert.ok(Client.DesiresResponseSchema.safeParse(des.json).success);

    const tl = await req("GET", "/kazusa/timeline");
    assert.equal(tl.status, 200);
    assert.ok(Client.TimelineResponseSchema.safeParse(tl.json).success);

    const ms = await req("GET", "/kazusa/milestones");
    assert.equal(ms.status, 200);
    assert.ok(Client.MilestonesResponseSchema.safeParse(ms.json).success);

    const mc = await req("GET", "/kazusa/machine");
    assert.equal(mc.status, 200);
    assert.ok(Client.MachineResponseSchema.safeParse(mc.json).success);
  });
});
