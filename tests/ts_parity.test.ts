import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

// Import REAL TypeScript source code directly from kazusa-ref!
import * as Client from "../../kazusa-ref/packages/client/src/index.ts";
import { weighReply, REPLY_RUBRIC } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/perception/reply-score.ts";
import { DESIRES_CONFIG } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/desires/config.ts";
import { anchorAt, levelsAt, startEffects, stateOf } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/desires/desires.ts";
import { withNote, withPlan, withField } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/memory/writes.ts";
import { lines, tidyBubbles } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/messaging/conversations.ts";
import { formatClock } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/context-engine/format.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const EVAL_BIN = path.join(GO_ROOT, "bin/parity-eval");
const TEST_PORT = 19879;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-ts-parity-test-token";
const HEADERS = {
  Authorization: `Bearer ${OWNER_TOKEN}`,
  "Content-Type": "application/json",
};

function evalGo(batch: Array<{ op: string; args: unknown }>): any[] {
  const out = execFileSync(EVAL_BIN, [], {
    input: JSON.stringify(batch),
    encoding: "utf8",
  });
  return JSON.parse(out);
}

// ============================================================================
// PART 1: DIFFERENTIAL TESTS (kazusa-ref TS source === kazusa-go Go binary)
// Zero database touched — pure 1:1 math & logic equivalence proof.
// ============================================================================
describe("Part 1: Differential Parity (kazusa-ref TS vs kazusa-go)", () => {
  test("perception/reply-score.ts weighReply matches Go perception.WeighReply across 10 cases", () => {
    const weights = REPLY_RUBRIC.shape.weights.parse({});
    const again = REPLY_RUBRIC.shape.again.parse({});
    const cases = [
      { scores: { need: "NOTHING", pull: "FRIEND", free: "YES", spark: "NO" }, habit: "ORDINARY", counts: { texts: 0, live: 0, ago: null, minutesLeft: null, asleep: false, player: false, outsider: false } },
      { scores: { need: "TALK", pull: "FRIEND", free: "YES", spark: "SOME" }, habit: "ORDINARY", counts: { texts: 1, live: 0, ago: 5, minutesLeft: 20, asleep: false, player: false, outsider: false } },
      { scores: { need: "ASK", pull: "COMPELS", free: "NO", spark: "STRONG" }, habit: "ORDINARY", counts: { texts: 0, live: 0, ago: null, minutesLeft: 30, asleep: false, player: false, outsider: false } },
      { scores: { need: "STUCK", pull: "NONE", free: "NO", spark: "NO" }, habit: "SLOW", counts: { texts: 0, live: 0, ago: null, minutesLeft: null, asleep: false, player: false, outsider: false } },
      { scores: { need: "STUCK", pull: "NONE", free: "NO", spark: "NO" }, habit: "SLOW", counts: { texts: 0, live: 0, ago: null, minutesLeft: 25, asleep: false, player: false, outsider: false } },
      { scores: { need: "TALK", pull: "FRIEND", free: "NO", spark: "NO" }, habit: "ORDINARY", counts: { texts: 2, live: 0, ago: null, minutesLeft: 180, asleep: true, player: false, outsider: false } },
      { scores: { need: "TALK", pull: "FRIEND", free: "NO", spark: "NO" }, habit: "ORDINARY", counts: { texts: 25, live: 0, ago: null, minutesLeft: 180, asleep: true, player: false, outsider: false } },
      { scores: { need: "ASK", pull: "SOME", free: "PEEK", spark: "NO", duty: "YES" }, habit: "ORDINARY", counts: { texts: 3, live: 1, ago: 2, minutesLeft: 40, asleep: false, player: false, outsider: false, group: { named: true, mine: 0 } } },
      { scores: { need: "TALK", pull: "NONE", free: "PEEK", spark: "NO" }, habit: "FLOODS", counts: { texts: 8, live: 2, ago: 10, minutesLeft: 15, asleep: false, player: false, outsider: false } },
      { scores: { need: "TALK", pull: "NONE", free: "NO", spark: "NO" }, habit: "ORDINARY", counts: { texts: 0, live: 0, ago: null, minutesLeft: 15, asleep: false, player: true, outsider: false } },
      { scores: { need: "INVALID", pull: "FRIEND", free: "YES", spark: "NO" }, habit: "ORDINARY", counts: { texts: 0, live: 0, ago: null, minutesLeft: null, asleep: false, player: false, outsider: false } },
    ];

    const goResults = evalGo(cases.map((c) => ({
      op: "weighReply",
      args: {
        ...c,
        counts: {
          ...c.counts,
          HasAgo: c.counts.ago !== null,
          Ago: c.counts.ago ?? 0,
          HasMinLeft: c.counts.minutesLeft !== null,
          MinutesLeft: c.counts.minutesLeft ?? 0,
        },
      },
    })));
    for (let i = 0; i < cases.length; i++) {
      const c = cases[i];
      const tsRes = weighReply(c.scores, {
        about: "reply",
        habit: c.habit as any,
        counts: c.counts as any,
        weights,
        again,
      });
      const goRes = goResults[i];
      if (tsRes === undefined) {
        assert.equal(goRes, null, `case ${i}: expected Go nil for invalid scores`);
      } else {
        assert.equal(goRes.when, tsRes.when, `case ${i} when mismatch: TS=${JSON.stringify(tsRes)} Go=${JSON.stringify(goRes)}`);
        if ("minutes" in tsRes && tsRes.minutes !== undefined) {
          assert.ok(Math.abs((goRes.minutes ?? 0) - tsRes.minutes) < 1e-6, `case ${i} minutes mismatch: TS=${tsRes.minutes} Go=${goRes.minutes}`);
        }
      }
    }
  });

  test("desires/desires.ts levelsAt + startEffects + stateOf match Go desires 1:1", () => {
    const cfg = DESIRES_CONFIG.parse({});
    const t0 = 1_700_000_000_000;
    const t1 = t0 + 3 * 3_600_000; // +3 hours drain
    const anchored = anchorAt(cfg, undefined, t0);
    const tsDrained = levelsAt(cfg, anchored, t1);
    const tsStates = Object.fromEntries(Object.entries(tsDrained).map(([k, v]) => [k, stateOf(cfg, v)]));

    const until = t0 + 60 * 60_000;
    const evalMid = t0 + 30 * 60_000;
    const tsEff = startEffects(cfg, anchored, { id: "t1", until }, { satiety: "full", energy: "full" });
    const tsMidLevels = levelsAt(cfg, tsEff, evalMid);

    const [goDrained, goMid] = evalGo([
      { op: "desiresLevelsAt", args: { record: { anchorAt: t0, levels: anchored.levels, drain: {} }, at: t1 } },
      { op: "desiresStartAndLevels", args: { anchorAt: t0, until, effects: { satiety: "full", energy: "full" }, evalAt: evalMid } },
    ]);

    for (const [k, v] of Object.entries(tsDrained)) {
      assert.ok(Math.abs(goDrained.levels[k] - v) < 1e-6, `drain level ${k}: TS=${v} Go=${goDrained.levels[k]}`);
      assert.equal(goDrained.states[k], tsStates[k], `drain state ${k}`);
    }
    for (const [k, v] of Object.entries(tsMidLevels)) {
      assert.ok(Math.abs(goMid[k] - v) < 1e-6, `effect level ${k}: TS=${v} Go=${goMid[k]}`);
    }
  });

  test("memory/writes.ts withNote + withPlan + withField match Go memory 1:1", () => {
    const page = "---\nname: \"Kazusa\"\nlearned: \"always known\"\n---\n\n# Kazusa\n\nLikes sweets.\n";
    const mem = "# Memory\n\n## Plans recorded for 2026-12-28\n\n- Eat cake\n";

    const tsNote = withNote(page, { date: "2026-12-28", source: "seen it", certainty: "sure", text: "Shared a parfait" });
    const tsPlan = withPlan(mem, "2026-12-28", "Meet Airi at 16:00");
    const tsField = withField(page, "relation", "\"close friend\"");

    const [goNote, goPlan, goField] = evalGo([
      { op: "withNote", args: { raw: page, date: "2026-12-28", source: "seen it", certainty: "sure", text: "Shared a parfait" } },
      { op: "withPlan", args: { raw: mem, date: "2026-12-28", plan: "Meet Airi at 16:00" } },
      { op: "withField", args: { raw: page, field: "relation", value: "\"close friend\"" } },
    ]);

    assert.equal(goNote, tsNote);
    assert.equal(goPlan, tsPlan);
    assert.equal(goField, tsField);
  });

  test("messaging conversations + composingMs match Go messaging 1:1", () => {
    const sample = "Hey there!\n\n*waves hand*\nWant some cake?";
    const tsLines = lines(sample);
    const tsTidyAloud = tidyBubbles(tsLines, true);
    const tsTidyText = tidyBubbles(tsLines, false);

    const compCases = [
      { text: "Hello, how are you doing today?", isSticker: false, medium: "typing" as const },
      { text: "今日はケーキを食べよう！", isSticker: false, medium: "speaking" as const },
      { text: "안녕하세요 반가워요", isSticker: false, medium: "typing" as const },
      { text: "happy", isSticker: true, medium: "typing" as const },
    ];

    const [goAloud, goText, ...goComps] = evalGo([
      { op: "linesAndTidy", args: { text: sample, aloud: true } },
      { op: "linesAndTidy", args: { text: sample, aloud: false } },
      ...compCases.map((c) => ({ op: "composingMs", args: c })),
    ]);

    assert.deepEqual(goAloud.lines, tsLines);
    assert.deepEqual(goAloud.tidy, tsTidyAloud);
    assert.deepEqual(goText.tidy, tsTidyText);
    for (let i = 0; i < compCases.length; i++) {
      const c = compCases[i];
      const tsMs = Client.composingMs(c.isSticker ? undefined : c.text, c.medium, Client.COMPOSING_RATES);
      assert.equal(goComps[i], tsMs, `composingMs case ${i}: TS=${tsMs} Go=${goComps[i]}`);
    }
  });

  test("context-engine formatClock + Go addressesThem/ledgerCutoff parity", () => {
    const addrCases = [
      { text: "Hey Kazusa, want cake?", chatKind: "group", memberCount: 4, names: ["kazusa-kyouyama", "Kazusa"], want: true },
      { text: "Hey Airi, want cake?", chatKind: "group", memberCount: 4, names: ["kazusa-kyouyama", "Kazusa"], want: false },
      { text: "カズサ、これ見て", chatKind: "group", memberCount: 4, names: ["kazusa-kyouyama", "カズサ"], want: true },
      { text: "hi", chatKind: "direct", memberCount: 2, names: ["kazusa-kyouyama", "Kazusa"], want: true },
    ];
    const cutoffCases = [
      { simTimeMs: 1_798_494_820_089, hours: 16, gridHours: 4 },
      { simTimeMs: 1_700_000_000_000, hours: 24, gridHours: 1 },
    ];
    const goRes = evalGo([
      ...addrCases.map((c) => ({ op: "addressesThem", args: c })),
      ...cutoffCases.map((c) => ({ op: "ledgerCutoff", args: c })),
    ]);
    for (let i = 0; i < addrCases.length; i++) {
      assert.equal(goRes[i], addrCases[i].want, `addressesThem case ${i}`);
    }
    for (let i = 0; i < cutoffCases.length; i++) {
      const c = cutoffCases[i];
      const step = c.gridHours * 3_600_000;
      const expected = Math.floor((c.simTimeMs - c.hours * 3_600_000) / step) * step;
      assert.equal(goRes[addrCases.length + i], expected, `ledgerCutoff case ${i}`);
    }
    assert.ok(formatClock(1_700_000_000_000, 1_700_000_000_000).length > 0);
  });
});

// ============================================================================
// PART 2: ISOLATED BLACK-BOX HTTP + SSE E2E TESTS AGAINST ./bin/kazusa
// Uses a throwaway temp dir (/root/.cache/kazusa-ts-test-*) & separate port.
// Live kazusa-go DB is NEVER touched!
// ============================================================================
describe("Part 2: Isolated HTTP + SSE E2E Parity (@kazusa/client vs ./bin/kazusa)", () => {
  const tmpRoot = `/root/.cache/kazusa-ts-test-${Date.now()}`;
  const tmpData = path.join(tmpRoot, "data");
  const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
  const tmpWs = path.join(tmpRoot, "world/workspaces");
  let proc: ReturnType<typeof spawn> | undefined;

  async function reqJSON(method: string, urlPath: string, body?: unknown) {
    const r = await fetch(BASE + urlPath, {
      method,
      headers: HEADERS,
      ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
    });
    const text = await r.text();
    let json: any = null;
    try { json = JSON.parse(text); } catch {}
    return { status: r.status, json, text };
  }

  before(async () => {
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpWs, "alice/wiki/people"), { recursive: true });
    fs.mkdirSync(path.join(tmpWs, "bob/wiki/people"), { recursive: true });
    fs.mkdirSync(path.join(tmpWs, "carol/wiki/people"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nname: "Sweets Cafe"\nplace: true\n---\n\n# Sweets Cafe\n\nA cozy cafe.\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n\n# Alice\n\nFriendly baker.\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/bob.md"), `---\nname: "Bob"\nhome: cafe\n---\n\n# Bob\n\nCoffee lover.\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/carol.md"), `---\nname: "Carol"\nhome: cafe\n---\n\n# Carol\n\nTea drinker.\n`);
    fs.writeFileSync(path.join(tmpWs, "alice/wiki/people/bob.md"), `---\nname: "Bob"\nlearned: "always known"\n---\n\n# Bob\n`);
    fs.writeFileSync(path.join(tmpWs, "bob/wiki/people/alice.md"), `---\nname: "Alice"\nlearned: "always known"\n---\n\n# Alice\n`);
    fs.writeFileSync(path.join(tmpWs, "alice/wiki/people/carol.md"), `---\nname: "Carol"\nlearned: "always known"\n---\n\n# Carol\n`);
    fs.writeFileSync(path.join(tmpWs, "carol/wiki/people/alice.md"), `---\nname: "Alice"\nlearned: "always known"\n---\n\n# Alice\n`);

    proc = spawn(KAZUSA_BIN, [], {
      cwd: GO_ROOT,
      env: {
        ...process.env,
        KAZUSA_PORT: String(TEST_PORT),
        KAZUSA_DATA_DIR: tmpData,
        KAZUSA_WIKI_DIR: tmpWiki,
        KAZUSA_WORKSPACES_DIR: tmpWs,
        KAZUSA_OWNER_TOKEN: OWNER_TOKEN,
        KAZUSA_PROVIDER_KEY: "",
        KAZUSA_BASE_URL: "",
        KAZUSA_DEFAULT_MODEL: "",
      },
      stdio: "pipe",
    });

    // Wait for isolated server health
    const deadline = Date.now() + 10_000;
    while (Date.now() < deadline) {
      try {
        const r = await fetch(BASE + "/kazusa/characters", { headers: HEADERS });
        if (r.ok) return;
      } catch {}
      await new Promise((r) => setTimeout(r, 150));
    }
    throw new Error("Isolated kazusa-go test server failed to start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 300));
    }
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("All core GET endpoints pass official @kazusa/client Zod schemas", async () => {
    const cases: Array<[string, any]> = [
      ["/kazusa/agents", Client.AgentsResponseSchema],
      ["/kazusa/characters", Client.CharactersResponseSchema],
      ["/kazusa/chats", Client.ChatsResponseSchema],
      ["/kazusa/observe/chats", Client.ObservedChatsResponseSchema],
      ["/kazusa/friends?character=alice", Client.FriendsResponseSchema],
      ["/kazusa/locations", Client.LocationsResponseSchema],
      ["/kazusa/stats", Client.StatsResponseSchema],
      ["/kazusa/desires", Client.DesiresResponseSchema],
      ["/kazusa/timeline", Client.TimelineResponseSchema],
      ["/kazusa/wiki", Client.WikiListResponseSchema],
      ["/kazusa/wiki/page?id=alice", Client.WikiPageResponseSchema],
      ["/kazusa/wiki/source?id=alice", Client.WikiSourceResponseSchema],
      ["/kazusa/wiki/form?id=alice", Client.WikiPageFormSchema],
      ["/kazusa/wiki/lint", Client.WikiLintResponseSchema],
      ["/kazusa/memory/runs?agent=alice", Client.MemoryRunsResponseSchema],
      ["/kazusa/providers", Client.ProvidersResponseSchema],
      ["/kazusa/models", Client.ModelsResponseSchema],
      ["/kazusa/models/voice", Client.VoiceModelsResponseSchema],
      ["/kazusa/voice?agent=alice", Client.VoiceResponseSchema],
      ["/kazusa/voice/cast", Client.VoiceCastResponseSchema],
      ["/kazusa/general", Client.GeneralSettingsSchema],
      ["/kazusa/context/settings", Client.ContextSettingsResponseSchema],
      ["/kazusa/bridges", Client.BridgesResponseSchema],
      ["/kazusa/machine", Client.MachineResponseSchema],
      ["/kazusa/usage", Client.UsageResponseSchema],
    ];
    for (const [ep, schema] of cases) {
      const { status, json } = await reqJSON("GET", ep);
      assert.equal(status, 200, `${ep} expected 200, got ${status}`);
      const parsed = schema.safeParse(json);
      assert.ok(parsed.success, `${ep} Zod failed: ${parsed.success ? "" : JSON.stringify(parsed.error.issues.slice(0, 3))}`);
    }
  });

  test("Clock pause / set_speed / advance + Friends add/delete match @kazusa/client schemas", async () => {
    const c1 = await reqJSON("POST", "/kazusa/clock", { action: "set_speed", speed: 3 });
    assert.equal(c1.status, 200);
    assert.equal(c1.json.clock.speed, 3);

    const c2 = await reqJSON("POST", "/kazusa/clock", { action: "set_speed", speed: 0 });
    assert.equal(c2.status, 200);
    assert.equal(c2.json.clock.speed, 0);

    const f0 = await reqJSON("GET", "/kazusa/friends?character=alice");
    assert.ok(f0.json.friends.includes("bob"), "alwaysKnew friendship alice<->bob must load from wiki frontmatter");

    const fDel = await reqJSON("POST", "/kazusa/friends/manage", { actor: "alice", who: "bob", action: "delete" });
    assert.equal(fDel.status, 200);
    assert.ok(Client.ManageFriendResponseSchema.safeParse(fDel.json).success);
    assert.equal(fDel.json.change, "deleted");

    const fAdd = await reqJSON("POST", "/kazusa/friends/manage", { actor: "alice", who: "bob", action: "add" });
    assert.equal(fAdd.status, 200);
    assert.equal(fAdd.json.change, "asked");
  });

  test("Send DM, create/rename/leave group, typing indicator & live SSE StreamEventSchema", async () => {
    const ac = new AbortController();
    const sseEvents: any[] = [];
    const sseTask = (async () => {
      const r = await fetch(BASE + "/kazusa/events", { headers: { Authorization: `Bearer ${OWNER_TOKEN}` }, signal: ac.signal });
      const reader = r.body!.getReader();
      const dec = new TextDecoder();
      let buf = "";
      try {
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          const parts = buf.split("\n\n");
          buf = parts.pop() || "";
          for (const part of parts) {
            const line = part.split("\n").find((l) => l.startsWith("data:"));
            if (!line) continue;
            sseEvents.push(JSON.parse(line.slice(5).trim()));
          }
        }
      } catch {}
    })();

    await new Promise((r) => setTimeout(r, 250));

    // Re-accept friendship alice <-> bob after prior test deleted it
    await reqJSON("POST", "/kazusa/friends/manage", { actor: "bob", who: "alice", action: "add" });

    // Kazusa rule: outside operator cannot directly DM an in-world NPC (only system agent / played character)
    const blocked = await reqJSON("POST", "/kazusa/send", {
      members: ["alice"],
      text: "Outsider probe",
    });
    assert.equal(blocked.status, 400, "expected Kazusa outsider DM guard to return 400");

    // Play as `alice` (real Kazusa player takeover) -> DM bob, type, create/rename/leave group, release
    const play = await reqJSON("POST", "/kazusa/player", { characterId: "alice" });
    assert.equal(play.status, 200, `play-as alice failed: ${play.text}`);

    const dm = await reqJSON("POST", "/kazusa/send", {
      members: ["bob"],
      text: "Hello Bob from isolated TS E2E!",
    });
    assert.equal(dm.status, 200, `DM send failed: ${dm.text}`);
    assert.ok(Client.SendResponseSchema.safeParse(dm.json).success, `SendResponseSchema failed: ${dm.text}`);

    // Trigger typing true -> false and verify SSE emits valid TypingStreamEventSchema
    const sk = dm.json.sessionKey;
    const tp1 = await reqJSON("POST", "/kazusa/typing", { sessionKey: sk, isTyping: true });
    assert.equal(tp1.status, 200);
    await new Promise((r) => setTimeout(r, 150));
    const tp2 = await reqJSON("POST", "/kazusa/typing", { sessionKey: sk, isTyping: false });
    assert.equal(tp2.status, 200);

    // Create a group as alice with bob + carol, rename it, then leave it
    const grp = await reqJSON("POST", "/kazusa/send", {
      members: ["bob", "carol"],
      title: "Test Club",
      text: "Welcome to Test Club!",
    });
    assert.equal(grp.status, 200, `Group send failed: ${grp.text}`);
    const gsk = grp.json.sessionKey;

    const ren = await reqJSON("POST", "/kazusa/chats/manage", {
      action: "rename",
      sessionKey: gsk,
      title: "Renamed Club",
    });
    assert.equal(ren.status, 200, `Rename failed: ${ren.text}`);
    assert.ok(Client.ManageChatResponseSchema.safeParse(ren.json).success, `ManageChatResponseSchema failed: ${ren.text}`);
    assert.equal(ren.json.chat.name, "Renamed Club");

    const lv = await reqJSON("POST", "/kazusa/chats/manage", {
      action: "leave",
      sessionKey: gsk,
    });
    assert.equal(lv.status, 200, `Leave failed: ${lv.text}`);
    assert.ok(Client.ManageChatResponseSchema.safeParse(lv.json).success);

    const rel = await reqJSON("POST", "/kazusa/player/release", { characterId: "alice" });
    assert.equal(rel.status, 200, `Release alice failed: ${rel.text}`);

    await new Promise((r) => setTimeout(r, 300));
    ac.abort();
    await sseTask;

    assert.ok(sseEvents.some((e) => e.type === "connected"), "missing connected SSE event");
    assert.ok(
      sseEvents.some((e) => e.type === "message" || (e.type === "observed" && e.event?.type === "message")),
      `missing message/observed SSE event; got types=${sseEvents.map((e) => e.type)}`,
    );
    assert.ok(
      sseEvents.some((e) => (e.type === "typing" && e.isTyping === true) || (e.type === "observed" && e.event?.type === "typing" && e.event?.isTyping === true)),
      `missing typing=true SSE event; got=${JSON.stringify(sseEvents.slice(0, 8))}`,
    );
    for (const ev of sseEvents) {
      const p = Client.StreamEventSchema.safeParse(ev);
      assert.ok(p.success, `SSE frame failed StreamEventSchema (${ev.type}): ${p.success ? "" : JSON.stringify(p.error.issues)}`);
    }
  });

  test("Wiki save, stale-hash 409 conflict, and delete match @kazusa/client contract", async () => {
    const s1 = await reqJSON("POST", "/kazusa/wiki/save", {
      id: "test-note",
      kind: "concept",
      text: "---\nname: \"Test Note\"\n---\n\n# Test Note\n\nVersion 1.\n",
      base: null,
    });
    assert.equal(s1.status, 200, `wiki save v1 failed: ${s1.text}`);
    assert.ok(Client.WikiSourceResponseSchema.safeParse(s1.json).success);

    // Stale base hash must return 409 Conflict
    const conflict = await reqJSON("POST", "/kazusa/wiki/save", {
      id: "test-note",
      text: "overwrite attempt",
      base: "wrong-stale-hash",
    });
    assert.equal(conflict.status, 409, `expected 409 on stale hash, got ${conflict.status}`);

    // Delete with current hash succeeds
    const del = await reqJSON("POST", "/kazusa/wiki/delete", {
      id: "test-note",
      base: s1.json.hash,
    });
    assert.equal(del.status, 200, `wiki delete failed: ${del.text}`);
  });
});
