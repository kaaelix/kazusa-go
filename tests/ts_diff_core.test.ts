import test, { describe } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import path from "node:path";
import { z } from "../../kazusa-ref/node_modules/zod/index.js";

// Import REAL TypeScript modules directly from kazusa-ref!
import { parsePlace, buildMap, routeBetween, describeTravel, ancestors, placeLabel, visibleFrom } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/location/map.ts";
import { crossings } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/location/encounters.ts";
import { seededRoll } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/location/judgment.ts";
import { usesOfMessage, withUse, activation } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/memory/familiarity.ts";
import { MEMORY_CONFIG } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/memory/config.ts";
import { ownChanges, withEntry, statsText } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/stats/stats.ts";
import { readFrontmatter } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/markdown/frontmatter.ts";
import { conversationId } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/messaging/conversations.ts";
import { stimulusKey } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/stimulus.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const EVAL_BIN = path.join(GO_ROOT, "bin/parity-eval");

function evalGo(batch: Array<{ op: string; args: unknown }>): any[] {
  const out = execFileSync(EVAL_BIN, [], {
    input: JSON.stringify(batch),
    encoding: "utf8",
  });
  return JSON.parse(out);
}

describe("Wave 1 Differential Parity: location, stats, memory/familiarity, markdown, stimulus & conversationId", () => {
  test("location/map.ts buildMap + routeBetween + describeTravel + ancestors + visibleFrom match Go 1:1", () => {
    const placeTexts = [
      `---\nplace_id: school\nname: Trinity\nentry_minutes: 1\n---\n\n# Trinity\nCampus.\n`,
      `---\nplace_id: club\nname: Sweets Club\nparent: school\nentry_minutes: 4\n---\n\n# Sweets Club\nTea and cakes.\n`,
      `---\nplace_id: station\nname: Station\nentry_minutes: 1\nconnections:\n  - to: school\n    ways:\n      - by: walk\n        minutes: 16\n      - by: bike\n        minutes: 8\n---\n\n# Station\nTrain station.\n`,
    ];
    const tsPlaces = placeTexts.map(parsePlace);
    const tsMap = buildMap(tsPlaces);
    const tsRoute = routeBetween(tsMap, "station", "club");
    const tsDesc = describeTravel(tsRoute);
    const tsLabel = placeLabel(tsMap, "club");
    const tsAnc = ancestors(tsMap, "club");
    const tsVis = visibleFrom(tsMap, "club");

    const [goRes] = evalGo([{
      op: "locationMap",
      args: { placeTexts, from: "station", to: "club", labelOf: "club", visibleOf: "club" },
    }]);

    assert.equal(goRes.error, "");
    assert.equal(goRes.minutes, tsRoute.minutes, `route minutes mismatch: TS=${tsRoute.minutes} Go=${goRes.minutes}`);
    assert.equal(goRes.describe, tsDesc, `describeTravel mismatch: TS=${JSON.stringify(tsDesc)} Go=${JSON.stringify(goRes.describe)}`);
    assert.equal(goRes.label, tsLabel, `placeLabel mismatch: TS=${JSON.stringify(tsLabel)} Go=${JSON.stringify(goRes.label)}`);
    assert.deepEqual(goRes.ancestors, tsAnc, `ancestors mismatch`);
    assert.deepEqual([...goRes.visible].sort(), [...tsVis].sort(), `visibleFrom mismatch`);
  });

  test("location/encounters.ts crossings + location/judgment.ts seededRoll match Go 1:1", () => {
    const now = 1_700_000_000_000;
    const recA = {
      placeId: "station",
      since: now,
      trip: {
        taskId: "tA",
        to: "club",
        departAt: now,
        arriveAt: now + 600_000,
        legs: [
          { placeId: "station", at: now },
          { placeId: "club", at: now + 600_000 },
        ],
      },
    };
    const recB = {
      placeId: "club",
      since: now,
      trip: {
        taskId: "tB",
        to: "station",
        departAt: now,
        arriveAt: now + 600_000,
        legs: [
          { placeId: "club", at: now },
          { placeId: "station", at: now + 600_000 },
        ],
      },
    };
    const tsCross = crossings({ id: "alice", record: recA as any }, { id: "bob", record: recB as any }, now, 60_000);
    const seed = ["encounter", "alice", "bob", "club", now];
    const tsRoll = seededRoll(seed);

    const [goCross, goRoll] = evalGo([
      { op: "locationCrossings", args: { a: { id: "alice", record: recA }, b: { id: "bob", record: recB }, now, windowMs: 60_000 } },
      { op: "seededRoll", args: { parts: seed } },
    ]);

    assert.equal(goCross.length, tsCross.length, `crossings count mismatch: TS=${JSON.stringify(tsCross)} Go=${JSON.stringify(goCross)}`);
    assert.equal(goCross[0].at, tsCross[0].at, `meeting time mismatch`);
    assert.equal(goCross[0].placeId, tsCross[0].placeId, `meeting placeId mismatch`);
    assert.ok(Math.abs(goRoll - tsRoll) < 1e-12, `seededRoll mismatch: TS=${tsRoll} Go=${goRoll}`);
  });

  test("memory/familiarity.ts usesOfMessage + withUse + ACT-R activation match Go 1:1", () => {
    const cfg = MEMORY_CONFIG.parse({}).familiarity;
    const t0 = 1_700_000_000_000;
    const HOUR = 3_600_000;

    const tsUses = usesOfMessage("alice", ["alice", "bob", "carol", "user:sensei"]);
    let tsRec: any = {};
    tsRec = withUse(tsRec, "bob", t0, cfg);
    tsRec = withUse(tsRec, "bob", t0 + 30 * 60_000, cfg); // within 1h -> no-op
    tsRec = withUse(tsRec, "bob", t0 + 2 * HOUR, cfg);    // same 24h episode -> update recent[-1]
    tsRec = withUse(tsRec, "bob", t0 + 30 * HOUR, cfg);   // new episode (>24h) -> count=2

    const tsAct = activation(tsRec.bob, t0 + 36 * HOUR, cfg.decay);

    const [goUses, r1] = evalGo([
      { op: "familiarityUses", args: { sender: "alice", audience: ["alice", "bob", "carol", "user:sensei"] } },
      { op: "familiarityWithUse", args: { record: {}, id: "bob", at: t0 } },
    ]);
    const [r2] = evalGo([{ op: "familiarityWithUse", args: { record: r1, id: "bob", at: t0 + 30 * 60_000 } }]);
    const [r3] = evalGo([{ op: "familiarityWithUse", args: { record: r2, id: "bob", at: t0 + 2 * HOUR } }]);
    const [r4] = evalGo([{ op: "familiarityWithUse", args: { record: r3, id: "bob", at: t0 + 30 * HOUR } }]);
    const [goAct] = evalGo([{ op: "familiarityActivation", args: { uses: r4.bob, now: t0 + 36 * HOUR, decay: cfg.decay } }]);

    assert.equal(goUses.length, tsUses.length, `usesOfMessage length mismatch: TS=${JSON.stringify(tsUses)} Go=${JSON.stringify(goUses)}`);
    assert.deepEqual(r4.bob, tsRec.bob, `withUse mismatch: TS=${JSON.stringify(tsRec.bob)} Go=${JSON.stringify(r4.bob)}`);
    assert.ok(Math.abs(goAct - tsAct) < 1e-9, `activation mismatch: TS=${tsAct} Go=${goAct}`);
  });

  test("stats/stats.ts ownChanges + withEntry + statsText match Go 1:1", () => {
    const catalog = [
      {
        name: "energy",
        description: "stamina",
        on: "character" as const,
        shown: "everyone" as const,
        changedBy: "character" as const,
        kind: "number" as const,
        min: 0,
        max: 10,
        initial: 5,
        bands: [{ name: "tired", min: 0 }, { name: "fresh", min: 6 }],
      },
    ];
    const tsChanges = ownChanges(catalog as any, undefined, { energy: "up" });
    let tsRec = withEntry(undefined, { name: "energy" }, { value: tsChanges[0].value, at: 1000, by: "character" });
    const tsTxt = statsText({
      catalog: catalog as any,
      record: tsRec,
      world: undefined,
      toward: [],
      present: [{ label: "Bob", catalog: catalog as any, record: { own: { energy: { value: 1, at: 1000, by: "character" } }, toward: {} } }],
    });

    const [goRes] = evalGo([{
      op: "statsEval",
      args: {
        catalog,
        record: null,
        changes: { energy: "up" },
        present: [{ label: "Bob", catalog, record: { own: { energy: { value: 1, at: 1000, by: "character" } }, toward: {} } }],
      },
    }]);

    assert.equal(goRes.changes.length, tsChanges.length);
    assert.equal(goRes.changes[0].value, tsChanges[0].value, `stat value mismatch: TS=${tsChanges[0].value} Go=${goRes.changes[0].value}`);
    assert.equal(goRes.text, tsTxt, `statsText mismatch:\nTS:\n${tsTxt}\nGO:\n${goRes.text}`);
  });

  test("markdown/frontmatter.ts + conversationId + stimulusKey SHA-256 match Go 1:1", () => {
    const md = `---\nname: "Kazusa"\nshort_name: "Kazu"\n---\n\n# Kazusa\n\nLikes sweets.\n`;
    const tsFM = readFrontmatter(md, z.object({ name: z.string(), short_name: z.string() }));

    const sk1 = "agent:alice:chat:direct:bob";
    const sk2 = "agent:bob:chat:direct:alice";
    const skGrp = "agent:alice:chat:group:g123";
    const tsCid1 = conversationId("alice", sk1);
    const tsCid2 = conversationId("bob", sk2);
    const tsCidGrp = conversationId("alice", skGrp);
    const tsStimKey = stimulusKey({ id: "del-42", sessionKey: sk1 });

    const [goFM, goCid1, goCid2, goCidGrp, goStimKey] = evalGo([
      { op: "frontmatter", args: { text: md } },
      { op: "conversationId", args: { participant: "alice", sessionKey: sk1 } },
      { op: "conversationId", args: { participant: "bob", sessionKey: sk2 } },
      { op: "conversationId", args: { participant: "alice", sessionKey: skGrp } },
      { op: "stimulusKey", args: { sessionKey: sk1, id: "del-42" } },
    ]);

    assert.equal(goFM.error, "");
    assert.equal(goFM.data.name, tsFM.data.name);
    assert.equal(goFM.data.short_name, tsFM.data.short_name);
    assert.equal(goFM.body, tsFM.body);
    assert.equal(goCid1.chatId, tsCid1, `direct conversationId mismatch: TS=${tsCid1} Go=${goCid1.chatId}`);
    assert.equal(goCid2.chatId, tsCid2, `symmetric direct conversationId mismatch`);
    assert.equal(goCid1.chatId, goCid2.chatId, `alice<->bob must share identical direct chatId`);
    assert.equal(goCidGrp.chatId, tsCidGrp, `group conversationId mismatch`);
    assert.equal(goStimKey, tsStimKey, `stimulusKey SHA256 mismatch: TS=${tsStimKey} Go=${goStimKey}`);
  });
});
