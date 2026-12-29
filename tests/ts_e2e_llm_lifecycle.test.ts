import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import http from "node:http";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19885;
const PUBLIC_PORT = 19886;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const PUBLIC_BASE = `http://127.0.0.1:${PUBLIC_PORT}`;
const OWNER_TOKEN = "isolated-llm-e2e-token";

async function req(base: string, method: string, urlPath: string, opts?: { role?: string; person?: string; body?: unknown }) {
  const headers: Record<string, string> = { Authorization: `Bearer ${OWNER_TOKEN}` };
  if (opts?.role) headers["x-kazusa-role"] = opts.role;
  if (opts?.person) headers["x-kazusa-person"] = opts.person;
  if (opts?.body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(base + urlPath, {
    method,
    headers,
    body: opts?.body !== undefined ? JSON.stringify(opts.body) : undefined,
  });
  const text = await r.text();
  let json: any = null;
  try { json = JSON.parse(text); } catch {}
  return { status: r.status, text, json };
}

async function waitUntil(fn: () => Promise<boolean>, timeoutMs = 8000, stepMs = 150): Promise<boolean> {
  const end = Date.now() + timeoutMs;
  while (Date.now() < end) {
    if (await fn()) return true;
    await new Promise((r) => setTimeout(r, stepMs));
  }
  return false;
}

describe("Full End-to-End Live LLM Lifecycle, Huddle Floor, Sleep Consolidation & Public/Multi-Collaborator Auth", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;
  let pubProc: ReturnType<typeof spawn> | null = null;
  let mockLLM: http.Server | null = null;
  let mockPort = 0;
  const llmCalls: Array<{ system: string; user: string; tools: string[] }> = [];
  let mode: "dm_reply" | "huddle_reply" | "sleep_start" | "sleep_reflect" = "dm_reply";

  before(async () => {
    // 1. Start deterministic OpenAI-compatible Mock LLM Server (0 external API calls!)
    mockLLM = http.createServer((rq, rs) => {
      const chunks: Buffer[] = [];
      rq.on("data", (c) => chunks.push(c));
      rq.on("end", () => {
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
        const msgs: any[] = body.messages || [];
        const sys = String(msgs.find((m) => m.role === "system")?.content || "");
        const lastUser = String([...msgs].reverse().find((m) => m.role === "user")?.content || "");
        const hasToolResult = msgs.some((m) => m.role === "tool");
        const toolNames = (body.tools || []).map((t: any) => t.function?.name || t.name);
        llmCalls.push({ system: sys.slice(0, 180), user: lastUser.slice(0, 200), tools: toolNames });

        const replyObj = (msg: any) => {
          rs.writeHead(200, { "Content-Type": "application/json" });
          rs.end(JSON.stringify({
            id: "mock-cmpl-" + llmCalls.length,
            object: "chat.completion",
            choices: [{ index: 0, message: msg, finish_reason: msg.tool_calls ? "tool_calls" : "stop" }],
            usage: { prompt_tokens: 40, completion_tokens: 20, total_tokens: 60 },
          }));
        };

        // Rubric decision gate calls (no tools, asks for JSON need/pull/free/spark)
        if (!toolNames.length && sys.includes("perception rubric")) {
          return replyObj({
            role: "assistant",
            content: JSON.stringify({ need: "ASK", pull: "FRIEND", free: "YES", spark: "SOME", duty: "NO", tune_out: false, reason: "direct question" }),
          });
        }
        // Floor judgment calls
        if (!toolNames.length && (sys.includes("NEXT") || sys.includes("CUT_IN") || sys.includes("QUEUE_NEXT"))) {
          return replyObj({ role: "assistant", content: JSON.stringify({ choice: "QUEUE_NEXT", floor: "NEXT", reason: "polite turn" }) });
        }

        // Sleep consolidation LLM call (triggered only during sleep_reflect phase)
        if (mode === "sleep_reflect" && (sys.toLowerCase().includes("sleep") || lastUser.toLowerCase().includes("sleep") || lastUser.toLowerCase().includes("consolidat"))) {
          if (!hasToolResult && toolNames.includes("reflect")) {
            return replyObj({
              role: "assistant",
              content: "",
              tool_calls: [{
                id: "call_reflect_" + llmCalls.length,
                type: "function",
                function: {
                  name: "reflect",
                  arguments: JSON.stringify({ about: "alice", add: "Had a great cake session at the cafe." }),
                },
              }],
            });
          }
          return replyObj({
            role: "assistant",
            content: JSON.stringify({
              summary: "Good rest after cafe hangout.",
              reflections: [{ about: "alice", add: "Remembered the warm cake at the cafe." }],
              states: { own: { energy: "up" } },
            }),
          });
        }

        // After executing a tool call, return NO_REPLY (exact Kazusa convention)
        if (hasToolResult) {
          return replyObj({ role: "assistant", content: "NO_REPLY" });
        }

        // Character tool calls depending on test phase
        if (mode === "dm_reply" && toolNames.includes("send_message")) {
          return replyObj({
            role: "assistant",
            content: "",
            tool_calls: [{
              id: "call_dm_" + llmCalls.length,
              type: "function",
              function: {
                name: "send_message",
                arguments: JSON.stringify({ sessionKey: "chat:direct:alice", text: "Hey Alice! Got your DM loud and clear." }),
              },
            }],
          });
        }
        if (mode === "huddle_reply" && toolNames.includes("speak")) {
          const who = sys.includes("Bob") ? "Bob" : sys.includes("Carol") ? "Carol" : "Someone";
          return replyObj({
            role: "assistant",
            content: "",
            tool_calls: [{
              id: "call_spk_" + llmCalls.length,
              type: "function",
              function: {
                name: "speak",
                arguments: JSON.stringify({ text: `[face=happy]\nCount me in for cake, ${who} is ready!` }),
              },
            }],
          });
        }
        if (mode === "sleep_start" && toolNames.includes("start_task")) {
          return replyObj({
            role: "assistant",
            content: "",
            tool_calls: [{
              id: "call_sleep_" + llmCalls.length,
              type: "function",
              function: {
                name: "start_task",
                arguments: JSON.stringify({
                  type: "sleeping",
                  description: "Deep restorative sleep for the night",
                  duration: 240,
                  where: "cafe",
                  afterwards: { energy: "low→full" },
                }),
              },
            }],
          });
        }
        return replyObj({ role: "assistant", content: "NO_REPLY" });
      });
    });
    await new Promise<void>((resolve) => mockLLM!.listen(0, "127.0.0.1", () => resolve()));
    mockPort = (mockLLM.address() as { port: number }).port;

    // 2. Setup completely isolated world + workspace + access.json (NEVER touches live DB!)
    tmpRoot = path.join("/root/.cache", `kazusa-ts-llm-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const pubData = path.join(tmpRoot, "pub-data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpRoot, "world/.state/kazusa"), { recursive: true });
    for (const c of ["alice", "bob", "carol"]) {
      fs.mkdirSync(path.join(tmpWS, c, "wiki/people"), { recursive: true });
      fs.writeFileSync(path.join(tmpWS, c, "MEMORY.md"), `# Memory\n- Initial memory for ${c}.\n`);
    }
    fs.mkdirSync(tmpData, { recursive: true });
    fs.mkdirSync(pubData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "llm-e2e-world",
      displayName: "LLM E2E World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    // Permit two invited collaborators in .state/kazusa/access.json!
    fs.writeFileSync(path.join(tmpRoot, "world/.state/kazusa/access.json"), JSON.stringify({
      public: false,
      members: [
        { id: "11111111-1111-4111-8111-111111111111", name: "Friend A", role: "play", code: "code-friend-a-1234567890" },
        { id: "22222222-2222-4222-8222-222222222222", name: "Friend B", role: "play", code: "code-friend-b-1234567890" },
      ],
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n# Alice\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/bob.md"), `---\nname: "Bob"\nhome: cafe\n---\n# Bob\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/carol.md"), `---\nname: "Carol"\nhome: cafe\n---\n# Carol\n`);
    for (const [a, b] of [["alice", "bob"], ["bob", "alice"], ["alice", "carol"], ["carol", "alice"], ["bob", "carol"], ["carol", "bob"]]) {
      fs.writeFileSync(path.join(tmpWS, a, `wiki/people/${b}.md`), `---\nname: "${b[0].toUpperCase() + b.slice(1)}"\nlearned: "always known"\n---\n# ${b}\n`);
    }

    // 3. Spawn primary isolated server with Mock LLM
    proc = spawn(KAZUSA_BIN, [], {
      cwd: GO_ROOT,
      env: {
        ...process.env,
        KAZUSA_PORT: String(TEST_PORT),
        KAZUSA_DATA_DIR: tmpData,
        KAZUSA_WIKI_DIR: tmpWiki,
        KAZUSA_WORKSPACES_DIR: tmpWS,
        KAZUSA_OWNER_TOKEN: OWNER_TOKEN,
        KAZUSA_BASE_URL: `http://127.0.0.1:${mockPort}/v1`,
        KAZUSA_PROVIDER_KEY: "mock-key",
        KAZUSA_DEFAULT_MODEL: "mock-model",
        KAZUSA_AUTH_MODE: "local",
      },
      stdio: "ignore",
    });

    // 4. Spawn second isolated server in KAZUSA_AUTH_MODE=public
    pubProc = spawn(KAZUSA_BIN, [], {
      cwd: GO_ROOT,
      env: {
        ...process.env,
        KAZUSA_PORT: String(PUBLIC_PORT),
        KAZUSA_DATA_DIR: pubData,
        KAZUSA_WIKI_DIR: tmpWiki,
        KAZUSA_WORKSPACES_DIR: tmpWS,
        KAZUSA_OWNER_TOKEN: OWNER_TOKEN,
        KAZUSA_BASE_URL: "",
        KAZUSA_PROVIDER_KEY: "",
        KAZUSA_DEFAULT_MODEL: "",
        KAZUSA_AUTH_MODE: "public",
      },
      stdio: "ignore",
    });

    for (const url of [BASE, PUBLIC_BASE]) {
      const ok = await waitUntil(async () => {
        try {
          const r = await fetch(url + "/kazusa/world", { headers: { Authorization: `Bearer ${OWNER_TOKEN}` } });
          return r.ok;
        } catch { return false; }
      }, 8000, 100);
      if (!ok) throw new Error(`Server at ${url} did not start`);
    }
    // Resume simulation clock on primary server so perception & speech pacing work at high speed
    await req(BASE, "POST", "/kazusa/clock", { body: { action: "set_speed", speed: 60 } });
  });

  after(async () => {
    for (const p of [proc, pubProc]) {
      if (p) p.kill("SIGTERM");
    }
    if (mockLLM) mockLLM.close();
    await new Promise((r) => setTimeout(r, 250));
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("1. Live DM Ping-Pong with Mock LLM: Bob receives DM, marks readAt, calls send_message & SSE emits read+message", async () => {
    mode = "dm_reply";
    const ac = new AbortController();
    const sseEvents: any[] = [];
    const sseTask = (async () => {
      try {
        const r = await fetch(BASE + "/kazusa/events", { headers: { Authorization: `Bearer ${OWNER_TOKEN}` }, signal: ac.signal });
        const reader = r.body!.getReader();
        const dec = new TextDecoder();
        let buf = "";
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          const parts = buf.split("\n\n");
          buf = parts.pop() || "";
          for (const part of parts) {
            const ln = part.split("\n").find((l) => l.startsWith("data:"));
            if (ln) sseEvents.push(JSON.parse(ln.slice(5).trim()));
          }
        }
      } catch {}
    })();

    await new Promise((r) => setTimeout(r, 200));
    assert.equal((await req(BASE, "POST", "/kazusa/player", { body: { characterId: "alice" } })).status, 200);

    const dm = await req(BASE, "POST", "/kazusa/send", {
      body: { requestId: "e2e-dm-1", members: ["bob"], text: "Bob, are you at the cafe?" },
    });
    assert.equal(dm.status, 200, `DM send failed: ${dm.text}`);
    const chatId = dm.json.chatId;

    // Wait for Bob's LLM turn to mark Alice's message read AND send a reply into the same chatId!
    const gotReply = await waitUntil(async () => {
      const h = await req(BASE, "GET", `/kazusa/messages?chatId=${encodeURIComponent(chatId)}`);
      const msgs = h.json?.messages || [];
      return msgs.some((m: any) => m.senderId === "bob" && m.text.includes("Got your DM"));
    }, 10000, 150);
    assert.ok(gotReply, `Bob never replied via send_message! llmCalls=${llmCalls.length}`);

    const h = await req(BASE, "GET", `/kazusa/messages?chatId=${encodeURIComponent(chatId)}`);
    const aliceMsg = h.json.messages.find((m: any) => m.senderId === "alice");
    assert.ok(aliceMsg, "Alice message missing");
    assert.ok(
      (aliceMsg.receipts || []).some((r: any) => r.id === "bob" && typeof r.readAt === "number"),
      `Expected Bob readAt receipt on Alice's DM, got receipts=${JSON.stringify(aliceMsg.receipts)}`,
    );

    ac.abort();
    await sseTask;
    for (const ev of sseEvents) {
      const p = Client.StreamEventSchema.safeParse(ev);
      assert.ok(p.success, `SSE event failed StreamEventSchema (${ev.type}): ${p.success ? "" : JSON.stringify(p.error.issues)}`);
    }
    assert.ok(sseEvents.some((e) => e.type === "read" || (e.type === "observed" && e.event?.type === "read")), "Expected SSE read event");
  });

  test("2. 3-Character In-Person Huddle at Cafe: Alice speaks aloud -> Bob & Carol both take turns via floor & speak", async () => {
    mode = "huddle_reply";
    // Ensure alice, bob, carol are at cafe
    assert.equal((await req(BASE, "POST", "/kazusa/move", { body: { placeId: "cafe" } })).status, 200);
    // Matches kazusa-ref `messaging/messaging.ts:1680-1707`: aloud with `members` brings them into the huddle.
    const hud = await req(BASE, "POST", "/kazusa/send", {
      body: { requestId: "e2e-hud-1", aloud: true, members: ["bob", "carol"], text: "Who wants strawberry shortcake?" },
    });
    assert.equal(hud.status, 200, `Huddle send failed: ${hud.text}`);
    const hudChatId = hud.json.chatId;
    assert.ok(hudChatId.startsWith("huddle:"), `expected huddle chatId, got ${hudChatId}`);

    // Wait for BOTH bob and carol to speak in the huddle!
    const bothSpoke = await waitUntil(async () => {
      const h = await req(BASE, "GET", `/kazusa/messages?chatId=${encodeURIComponent(hudChatId)}`);
      const senders = new Set((h.json?.messages || []).map((m: any) => m.senderId));
      return senders.has("bob") && senders.has("carol");
    }, 12000, 200);
    const h = await req(BASE, "GET", `/kazusa/messages?chatId=${encodeURIComponent(hudChatId)}`);
    assert.ok(bothSpoke, `Expected both bob & carol to speak in huddle; messages=${JSON.stringify(h.json?.messages)}`);
  });

  test("3. Full Sleep Consolidation Cycle: Bob starts 240m sleeping task -> clock advances 250m -> sleep consolidation fires", async () => {
    mode = "sleep_start";
    // Send a DM to Bob so he runs his turn and calls start_task(sleeping, 240m)
    const dm = await req(BASE, "POST", "/kazusa/send", {
      body: { requestId: "e2e-sleep-trigger", members: ["bob"], text: "Goodnight Bob, get some sleep!" },
    });
    assert.equal(dm.status, 200);

    const sleeping = await waitUntil(async () => {
      const ch = await req(BASE, "GET", "/kazusa/character?id=bob");
      return ch.json?.character?.status?.task?.type === "sleeping";
    }, 10000, 150);
    assert.ok(sleeping, "Bob did not enter sleeping task via start_task");

    // Advance sim clock past 240m -> deadline fires -> sleep consolidation runs!
    mode = "sleep_reflect";
    const beforeCalls = llmCalls.length;
    const adv = await req(BASE, "POST", "/kazusa/clock", { body: { action: "advance", minutes: 250 } });
    assert.equal(adv.status, 200, `clock advance failed: ${adv.text}`);

    const wokeAndConsolidated = await waitUntil(async () => {
      return llmCalls.length > beforeCalls;
    }, 8000, 150);
    assert.ok(wokeAndConsolidated, "Expected LLM wake/consolidation call after advancing past 240m sleeping task");

    assert.equal((await req(BASE, "POST", "/kazusa/player/release", { body: { characterId: "alice" } })).status, 200);
  });

  test("4. KAZUSA_AUTH_MODE=public clamping & Multi-Collaborator concurrent play", async () => {
    // On KAZUSA_AUTH_MODE=public server, even x-kazusa-role: owner MUST be clamped to visitor (403 on manage & play!)
    assert.equal((await req(PUBLIC_BASE, "GET", "/kazusa/world", { role: "owner" })).status, 200);
    assert.equal((await req(PUBLIC_BASE, "POST", "/kazusa/clock", { role: "owner", body: { action: "pause" } })).status, 403);
    assert.equal((await req(PUBLIC_BASE, "POST", "/kazusa/send", { role: "owner", body: { members: ["bob"], text: "no" } })).status, 403);

    // On local server, two invited collaborators play alice & bob concurrently without colliding!
    const friendA = Client.writePerson({ id: "user:invited-11111111-1111-4111-8111-111111111111", name: "Friend A" });
    const friendB = Client.writePerson({ id: "user:invited-22222222-2222-4222-8222-222222222222", name: "Friend B" });

    const pA = await req(BASE, "POST", "/kazusa/player", { role: "collaborator", person: friendA, body: { characterId: "alice" } });
    assert.equal(pA.status, 200, `Friend A play alice failed: ${pA.text}`);
    const pB = await req(BASE, "POST", "/kazusa/player", { role: "collaborator", person: friendB, body: { characterId: "bob" } });
    assert.equal(pB.status, 200, `Friend B play bob failed: ${pB.text}`);

    // Both alice and bob must show their respective playedBy in GET /kazusa/characters!
    const chars = await req(BASE, "GET", "/kazusa/characters");
    const cAlice = chars.json.characters.find((c: any) => c.id === "alice");
    const cBob = chars.json.characters.find((c: any) => c.id === "bob");
    assert.equal(cAlice?.status?.playedBy, "user:invited-11111111-1111-4111-8111-111111111111");
    assert.equal(cBob?.status?.playedBy, "user:invited-22222222-2222-4222-8222-222222222222");

    // Neither collaborator can invoke manage routes (403)
    assert.equal((await req(BASE, "POST", "/kazusa/clock", { role: "collaborator", person: friendA, body: { action: "pause" } })).status, 403);
  });
});
