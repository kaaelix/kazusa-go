import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19884;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-wave5-token";

async function req(method: string, urlPath: string, body?: unknown) {
  const headers: Record<string, string> = { Authorization: `Bearer ${OWNER_TOKEN}` };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(BASE + urlPath, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await r.text();
  let json: any = null;
  try { json = JSON.parse(text); } catch {}
  return { status: r.status, text, json };
}

describe("Wave 5 E2E Parity: Wiki/Editor, General, Models, Providers, Voices, Usage, Bridges, Memory Runs & Brain Trace", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;

  before(async () => {
    tmpRoot = path.join("/root/.cache", `kazusa-ts-w5-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "wave5-world",
      displayName: "Wave 5 Platform World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n# Alice\n`);
    fs.writeFileSync(path.join(tmpWS, "alice/MEMORY.md"), `# Memory\n- Loves cake.\n`);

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
    throw new Error("Wave 5 kazusa-go did not start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 200));
    }
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("editor/register.test.ts: wiki list, page, lint, source, character, reach, backdrops, form & memory save", async () => {
    const wiki = await req("GET", "/kazusa/wiki");
    assert.equal(wiki.status, 200, `GET /kazusa/wiki failed: ${wiki.text}`);
    assert.ok(Client.WikiListResponseSchema.safeParse(wiki.json).success, `WikiListResponseSchema failed: ${wiki.text}`);

    const pg = await req("GET", "/kazusa/wiki/page?id=alice");
    assert.equal(pg.status, 200, `GET /kazusa/wiki/page failed: ${pg.text}`);
    assert.ok(Client.WikiPageResponseSchema.safeParse(pg.json).success, `WikiPageResponseSchema failed: ${pg.text}`);

    const lint = await req("GET", "/kazusa/wiki/lint");
    assert.equal(lint.status, 200, `GET /kazusa/wiki/lint failed: ${lint.text}`);
    assert.ok(Client.WikiLintResponseSchema.safeParse(lint.json).success, `WikiLintResponseSchema failed: ${lint.text}`);

    const src = await req("GET", "/kazusa/wiki/source?id=alice");
    assert.equal(src.status, 200, `GET /kazusa/wiki/source failed: ${src.text}`);
    assert.ok(Client.WikiSourceResponseSchema.safeParse(src.json).success, `WikiSourceResponseSchema failed: ${src.text}`);

    const ch = await req("GET", "/kazusa/wiki/character?id=alice");
    assert.equal(ch.status, 200, `GET /kazusa/wiki/character failed: ${ch.text}`);
    assert.ok(Client.WikiCharacterResponseSchema.safeParse(ch.json).success, `WikiCharacterResponseSchema failed: ${ch.text}`);

    const reach = await req("GET", "/kazusa/wiki/reach?id=alice");
    assert.equal(reach.status, 200, `GET /kazusa/wiki/reach failed: ${reach.text}`);
    assert.ok(Client.WikiReachResponseSchema.safeParse(reach.json).success, `WikiReachResponseSchema failed: ${reach.text}`);

    const bd = await req("GET", "/kazusa/wiki/backdrops");
    assert.equal(bd.status, 200, `GET /kazusa/wiki/backdrops failed: ${bd.text}`);
    assert.ok(Client.WikiBackdropsResponseSchema.safeParse(bd.json).success, `WikiBackdropsResponseSchema failed: ${bd.text}`);

    const form = await req("GET", "/kazusa/wiki/form?id=alice");
    assert.equal(form.status, 200, `GET /kazusa/wiki/form failed: ${form.text}`);
    assert.ok(Client.WikiPageFormSchema.safeParse(form.json).success, `WikiPageFormSchema failed: ${form.text}`);

    const memSave = await req("POST", "/kazusa/wiki/memory/save", {
      id: "alice",
      text: "# Memory\n- Loves cake and tea.\n",
      base: ch.json.memory?.hash ?? null,
    });
    assert.equal(memSave.status, 200, `wiki/memory/save failed: ${memSave.text}`);

    const runs = await req("GET", "/kazusa/memory/runs");
    assert.equal(runs.status, 200, `GET /kazusa/memory/runs failed: ${runs.text}`);
  });

  test("models, decisions, embedding, picture, voice models, thinking & providers match @kazusa/client schemas", async () => {
    const checks: Array<[string, any]> = [
      ["/kazusa/models", Client.ModelsResponseSchema],
      ["/kazusa/models/decision", Client.DecisionModelsResponseSchema],
      ["/kazusa/models/embedding", Client.EmbeddingModelsResponseSchema],
      ["/kazusa/models/picture", Client.PictureModelsResponseSchema],
      ["/kazusa/models/voice", Client.VoiceModelsResponseSchema],
      ["/kazusa/providers", Client.ProvidersResponseSchema],
      ["/kazusa/voice/cast", Client.VoiceCastResponseSchema],
      ["/kazusa/usage", Client.UsageResponseSchema],
      ["/kazusa/bridges", Client.BridgesResponseSchema],
      ["/kazusa/bridges/account", Client.BridgeAccountResponseSchema],
      ["/kazusa/brain/trace?id=alice", Client.BrainTraceResponseSchema],
    ];
    for (const [ep, schema] of checks) {
      const r = await req("GET", ep);
      assert.equal(r.status, 200, `GET ${ep} returned ${r.status}: ${r.text}`);
      const p = schema.safeParse(r.json);
      assert.ok(p.success, `GET ${ep} failed schema: ${p.success ? "" : JSON.stringify(p.error.issues)} body=${r.text.slice(0, 300)}`);
    }

    // General profile read & save
    const gen0 = await req("GET", "/kazusa/general");
    assert.equal(gen0.status, 200, `GET /kazusa/general failed: ${gen0.text}`);
    const genSave = await req("POST", "/kazusa/general/save", {
      text: "# About Sensei\n\nLikes coffee.\n",
      base: gen0.json.hash ?? null,
    });
    assert.equal(genSave.status, 200, `POST /kazusa/general/save failed: ${genSave.text}`);

    // Voice settings read & save
    const vs0 = await req("GET", "/kazusa/voice/settings");
    assert.equal(vs0.status, 200, `GET /kazusa/voice/settings failed: ${vs0.text}`);

    // Brain abort returns valid BrainAbortResponseSchema
    const ab = await req("POST", "/kazusa/brain/abort", { agentId: "alice" });
    assert.equal(ab.status, 200, `POST /kazusa/brain/abort failed: ${ab.text}`);
    assert.ok(Client.BrainAbortResponseSchema.safeParse(ab.json).success, `BrainAbortResponseSchema failed: ${ab.text}`);

    // Bridge link code without a Discord bot token must refuse with 409 (matches bridges/register.test.ts)
    const bc = await req("POST", "/kazusa/bridges/account/code", {});
    assert.equal(bc.status, 409, `expected 409 without Discord bot token, got ${bc.status}: ${bc.text}`);
  });
});
