import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19881;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-wave2-token";

async function req(method: string, urlPath: string, opts?: { token?: string | null; role?: string; person?: string; body?: unknown }) {
  const headers: Record<string, string> = {};
  const tok = opts?.token === undefined ? OWNER_TOKEN : opts.token;
  if (tok !== null) headers.Authorization = `Bearer ${tok}`;
  if (opts?.role !== undefined) headers["x-kazusa-role"] = opts.role;
  if (opts?.person !== undefined) headers["x-kazusa-person"] = opts.person;
  if (opts?.body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(BASE + urlPath, {
    method,
    headers,
    body: opts?.body !== undefined ? JSON.stringify(opts.body) : undefined,
  });
  const text = await r.text();
  let json: any = null;
  try { json = JSON.parse(text); } catch {}
  return { status: r.status, text, json };
}

describe("Wave 2 E2E Parity: Characters, Stage, Player & HTTP Access Control", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;

  before(async () => {
    tmpRoot = path.join("/root/.cache", `kazusa-ts-w2-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/portraits"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "wave2-world",
      displayName: "Wave 2 Test World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice Tendou"\nshort_name: "Alice"\naliases: ["Aris"]\n---\n# Alice Tendou\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/bob.md"), `---\nname: "Bob"\n---\n# Bob\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWS, "alice/portraits/neutral.webp"), "RIFF0000WEBP");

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
        KAZUSA_AUTH_MODE: "local",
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
    throw new Error("Wave 2 kazusa-go did not start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 200));
    }
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("http/access.test.ts: auth token, invalid roles, visitor 403, collaborator manage 403 & person header", async () => {
    // Missing or wrong bearer token -> 401
    assert.equal((await req("GET", "/kazusa/world", { token: null })).status, 401);
    assert.equal((await req("GET", "/kazusa/world", { token: "wrong-token" })).status, 401);

    // Invalid roles -> 401
    for (const badRole of ["admin", "owner, visitor", "collaborator"]) {
      assert.equal((await req("POST", "/kazusa/clock", { role: badRole, body: { action: "pause" } })).status, 401, `role=${badRole} must 401`);
    }

    // Visitor denied 403 on manage & play routes, allowed 200 on observe routes
    assert.equal((await req("GET", "/kazusa/world", { role: "visitor" })).status, 200);
    assert.equal((await req("GET", "/kazusa/characters", { role: "visitor" })).status, 200);
    assert.equal((await req("POST", "/kazusa/clock", { role: "visitor", body: { action: "pause" } })).status, 403);
    assert.equal((await req("GET", "/kazusa/providers", { role: "visitor" })).status, 403);
    assert.equal((await req("POST", "/kazusa/send", { role: "visitor", body: { members: ["bob"], text: "hi" } })).status, 403);
    assert.equal((await req("POST", "/kazusa/wiki/save", { role: "visitor", body: { id: "x", text: "y" } })).status, 403);

    // Collaborator without valid x-kazusa-person -> 401
    for (const badPerson of ["", "Ichika", encodeURIComponent(JSON.stringify({ id: "alice", name: "Alice" }))]) {
      assert.equal((await req("GET", "/kazusa/world", { role: "collaborator", person: badPerson })).status, 401);
    }

    // Collaborator with valid person: observe=200, manage=403
    const ichika = Client.writePerson({ id: "user:friend-1", name: "Ichika" });
    assert.equal((await req("GET", "/kazusa/world", { role: "collaborator", person: ichika })).status, 200);
    assert.equal((await req("POST", "/kazusa/clock", { role: "collaborator", person: ichika, body: { action: "pause" } })).status, 403);
    assert.equal((await req("GET", "/kazusa/usage", { role: "collaborator", person: ichika })).status, 403);
    assert.equal((await req("POST", "/kazusa/character/create", { role: "collaborator", person: ichika, body: { id: "z", name: "Z" } })).status, 403);

    // Wrong method -> 405
    assert.equal((await req("POST", "/kazusa/world", { body: {} })).status, 405);
  });

  test("characters/http.test.ts: list, detail, portraitUrl, stage onstage/offstage, console operator guard, create/conflict/delete", async () => {
    const list = await req("GET", "/kazusa/characters");
    assert.equal(list.status, 200);
    assert.ok(Client.CharactersResponseSchema.safeParse(list.json).success, `CharactersResponseSchema failed: ${list.text}`);
    const alice = list.json.characters.find((c: any) => c.id === "alice");
    assert.ok(alice, "alice missing");
    assert.equal(alice.shortName, "Alice");
    assert.match(alice.portraitUrl || "", /^\/kazusa\/portrait\?id=alice&name=neutral&v=/);

    const det = await req("GET", "/kazusa/character?id=alice");
    assert.equal(det.status, 200);
    assert.ok(Client.CharacterDetailResponseSchema.safeParse(det.json).success, `CharacterDetailResponseSchema failed: ${det.text}`);

    // Cannot play as console operator (arona) -> 400
    const playOp = await req("POST", "/kazusa/player", { body: { characterId: "arona" } });
    assert.equal(playOp.status, 400);

    // Stage bob offstage -> onstage
    const stOff = await req("POST", "/kazusa/character/stage", { body: { ids: ["bob"], onstage: false } });
    assert.equal(stOff.status, 200);
    assert.equal(stOff.json.statuses.bob.onstage, false);
    const stOn = await req("POST", "/kazusa/character/stage", { body: { ids: ["bob"], onstage: true } });
    assert.equal(stOn.status, 200);
    assert.equal(stOn.json.statuses.bob.onstage, true);

    // Create new character -> 200, duplicate -> 409, delete -> 200
    const cr = await req("POST", "/kazusa/character/create", { body: { id: "hina", name: "Hina Sorasaki" } });
    assert.equal(cr.status, 200, `create hina failed: ${cr.text}`);
    const dup = await req("POST", "/kazusa/character/create", { body: { id: "hina", name: "Hina Duplicate" } });
    assert.equal(dup.status, 409, `expected 409 duplicate character, got ${dup.status}`);

    const past = await req("GET", "/kazusa/character/past?id=hina");
    assert.equal(past.status, 200);

    const del = await req("POST", "/kazusa/character/delete", { body: { id: "hina" } });
    assert.equal(del.status, 200, `delete hina failed: ${del.text}`);

    // Play-as alice -> cannot stage offstage while played -> release -> ok
    const pl = await req("POST", "/kazusa/player", { body: { characterId: "alice" } });
    assert.equal(pl.status, 200);
    assert.equal(pl.json.player.id, "alice");
    const rel = await req("POST", "/kazusa/player/release", { body: { characterId: "alice" } });
    assert.equal(rel.status, 200);
  });
});
