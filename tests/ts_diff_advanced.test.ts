import test, { describe } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import http from "node:http";
import path from "node:path";

// Import REAL TypeScript source modules from kazusa-ref!
import { mergeMarkdown, sameMarkdown } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/world-update/merge.ts";
import { guestId, guestName } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/bridges/bridge.ts";
import { voiceIdIn } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/voices/elevenlabs.ts";
import { spacing, score } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/voices/moment.ts";
import { waveSeconds, isWave, speakingCue } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/voices/profiles.ts";
import { openAiEmbedder } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/memory/embeddings.ts";
import { notesWithin } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/taskman/notes.ts";
import { skillRevision } from "../../kazusa-ref/apps/kazusa/plugins/kazusa/src/skills/character-skills.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const EVAL_BIN = path.join(GO_ROOT, "bin/parity-eval");

function evalGo(batch: Array<{ op: string; args: unknown }>): any[] {
  const out = execFileSync(EVAL_BIN, [], {
    input: JSON.stringify(batch),
    encoding: "utf8",
  });
  return JSON.parse(out);
}

function evalGoAsync(batch: Array<{ op: string; args: unknown }>): Promise<any[]> {
  return new Promise((resolve, reject) => {
    const child = spawn(EVAL_BIN, [], { stdio: ["pipe", "pipe", "pipe"] });
    const chunks: Buffer[] = [];
    const errChunks: Buffer[] = [];
    child.stdout.on("data", (c) => chunks.push(c));
    child.stderr.on("data", (c) => errChunks.push(c));
    child.on("error", reject);
    child.on("close", (code) => {
      if (code !== 0) reject(new Error(`parity-eval exit ${code}: ${Buffer.concat(errChunks).toString()}`));
      else resolve(JSON.parse(Buffer.concat(chunks).toString("utf8")));
    });
    child.stdin.end(JSON.stringify(batch));
  });
}

const page = (front: string, body: string) => `---\n${front}\n---\n\n${body}\n`;

// Build a minimal valid 1-second 48kHz 16-bit mono PCM WAV header + payload
function makeWav(seconds: number): Buffer {
  const sampleRate = 48000;
  const numChannels = 1;
  const bitsPerSample = 16;
  const dataBytes = Math.round(seconds * sampleRate * numChannels * (bitsPerSample / 8));
  const buf = Buffer.alloc(44 + dataBytes);
  buf.write("RIFF", 0);
  buf.writeUInt32LE(36 + dataBytes, 4);
  buf.write("WAVE", 8);
  buf.write("fmt ", 12);
  buf.writeUInt32LE(16, 16);
  buf.writeUInt16LE(1, 20);
  buf.writeUInt16LE(numChannels, 22);
  buf.writeUInt32LE(sampleRate, 24);
  buf.writeUInt32LE(sampleRate * numChannels * (bitsPerSample / 8), 28);
  buf.writeUInt16LE(numChannels * (bitsPerSample / 8), 32);
  buf.writeUInt16LE(bitsPerSample, 34);
  buf.write("data", 36);
  buf.writeUInt32LE(dataBytes, 40);
  return buf;
}

describe("Steps 2-5 Differential & Mock-HTTP Parity: world-update, bridges, voices, embeddings, taskman & skills", () => {
  test("world-update/merge.ts mergeMarkdown (all 8 merge.test.ts scenarios) + sameMarkdown match Go 1:1", () => {
    const world = { owner: "world" as const, layout: "keep" as const };
    const personal = { owner: "personal" as const, layout: "keep" as const };

    const cases = [
      {
        name: "creator version of untouched fields + play seen",
        base: page("name: Old\nsummary: Old summary.", "# Old\n\nOld lead."),
        template: page("name: New\nsummary: New summary.", "# New\n\nNew lead."),
        live: page("name: Old\nsummary: Old summary.\nseen: 2026-11-01", "# Old\n\nOld lead."),
        policy: personal,
      },
      {
        name: "keeps play-only sections & edits + adds template section",
        base: "# Memory\n\n## Long-Term Goals\n\n- Pass exams.\n",
        template: "# Memory\n\n## Long-Term Goals\n\n- Pass exams.\n\n## My usual week\n\n- Class.\n",
        live: "# Memory\n\n## Long-Term Goals\n\n- Pass exams, somehow.\n\n## Lately\n\nTired.\n",
        policy: personal,
      },
      {
        name: "conflict on lead keeps live side",
        base: page("name: A", "# A\n\nOne."),
        template: page("name: A", "# A\n\nTwo."),
        live: page("name: A", "# A\n\nThree."),
        policy: world,
      },
      {
        name: "personal fields win, world name follows template",
        base: undefined,
        template: page("place_id: x\nname: Trinity Square\nlearned: always known", "Mine."),
        live: page("place_id: x\nname: Trinity Plaza\nlearned: been there", ""),
        policy: personal,
      },
      {
        name: "map layout keep vs reset",
        base: page("name: P", "# P"),
        template: page("name: P\nparent: q", "# P"),
        live: page("name: P\nmap: { x: 0.1, y: 0.2 }", "# P"),
        policy: { owner: "world" as const, layout: "reset" as const },
      },
      {
        name: "unions History bullets line by line",
        base: "# P\n\n## History\n\n- 2026-01-01 — Built.\n",
        template: "# P\n\n## History\n\n- 2026-01-01 — Built.\n- 2026-02-01 — Repainted.\n",
        live: "# P\n\n## History\n\n- 2026-01-01 — Built.\n- 2026-11-02 — Burned down.\n",
        policy: world,
      },
    ];

    const goResults = evalGo([
      ...cases.map((c) => ({
        op: "mergeMarkdown",
        args: { base: c.base ?? null, template: c.template, live: c.live, policy: c.policy },
      })),
      {
        op: "sameMarkdown",
        args: {
          a: page('summary:\n  "One long\n  summary."', "# A\n\nSome text\nwrapped."),
          b: page('summary: "One long summary."', "# A\n\nSome text wrapped."),
        },
      },
    ]);

    for (let i = 0; i < cases.length; i++) {
      const c = cases[i];
      const tsRes = mergeMarkdown(c.base, c.template, c.live, c.policy);
      const goRes = goResults[i];
      assert.deepEqual(goRes.conflicts ?? [], tsRes.conflicts.map((x) => x.part), `case "${c.name}" conflicts mismatch`);
      assert.equal(goRes.keptTheirs, tsRes.keptTheirs, `case "${c.name}" keptTheirs mismatch`);
      assert.equal(
        sameMarkdown(goRes.text, tsRes.text),
        true,
        `case "${c.name}" merged text semantic mismatch:\nTS:\n${tsRes.text}\nGO:\n${goRes.text}`,
      );
    }

    const tsSame = sameMarkdown(
      page('summary:\n  "One long\n  summary."', "# A\n\nSome text\nwrapped."),
      page('summary: "One long summary."', "# A\n\nSome text wrapped."),
    );
    assert.equal(goResults[cases.length], tsSame, "sameMarkdown wrapping parity mismatch");
  });

  test("bridges/bridge.ts guestId + guestName match Go bridges 1:1", () => {
    const tsGid = guestId("discord", "123456789012345678");
    const tsGname = guestName("  Sensei   Bot  ");
    const [goRes] = evalGo([{
      op: "bridgeHelpers",
      args: {
        platform: "discord",
        accountId: "123456789012345678",
        rawName: "  Sensei   Bot  ",
        webhookRaw: "Kazusa Kyouyama",
        mentionText: "Hey @Alice and @Bob!",
        names: { alice: "Alice", bob: "Bob" },
        readableIn: "Hello <@12345>!",
        mentions: { "12345": "Sensei" },
      },
    }]);
    assert.equal(goRes.guestId, tsGid, `guestId mismatch: TS=${tsGid} Go=${goRes.guestId}`);
    assert.equal(goRes.guestName, tsGname, `guestName mismatch: TS=${tsGname} Go=${goRes.guestName}`);
    assert.equal(goRes.readable, "Hello @Sensei!");
  });

  test("voices/moment.ts + elevenlabs.ts + profiles.ts match Go voices 1:1", () => {
    const wav = makeWav(1.5);
    const now = 1_700_000_000_000;
    const sent = [now - 2 * 3_600_000];
    const weights = {
      limit: 0.5,
      them: { ABOVE: 0.3, DISTANT: 0.4, JUNIOR: 0.7, CLOSE: 1.0 },
      news: { ONE_LINE: 0.2, NOTHING: 0.1, LIVELY: 0.7, STORY: 1.0 },
      still: { FREE: 0.3, AWKWARD: 0.7, HARD: 1.0 },
      moving: { FREE: 0.6, AWKWARD: 0.9, HARD: 1.0 },
      around: { HUSH: 0.1, SOME: 0.6, FINE: 1.0 },
    };
    const answers = { them: "CLOSE", news: "STORY", typing: "AWKWARD", around: "FINE" } as const;

    const tsVid = voiceIdIn("https://elevenlabs.io/app/voice-library?voiceId=21m00Tcm4TlvDq8ikWAM");
    const tsWave = isWave(wav);
    const tsSec = waveSeconds(wav);
    const tsSp = spacing(now, sent, undefined);
    const tsSc = score(weights as any, answers as any, true, tsSp, 1.0);
    const tsCue = speakingCue("warm, soft", "custom", "happy", true);

    const [goRes] = evalGo([{
      op: "voiceHelpers",
      args: {
        pasted: "https://elevenlabs.io/app/voice-library?voiceId=21m00Tcm4TlvDq8ikWAM",
        wavB64: wav.toString("base64"),
        nowMs: now,
        sentMs: sent,
        hasTrip: false,
        tripFromMs: 0,
        weights,
        answers,
        moving: true,
        habit: 1.0,
        style: "warm, soft",
        source: "custom",
        mood: "happy",
        angle: true,
      },
    }]);

    assert.equal(goRes.voiceId, tsVid, `voiceIdIn mismatch: TS=${tsVid} Go=${goRes.voiceId}`);
    assert.equal(goRes.isWave, tsWave, `isWave mismatch`);
    assert.ok(Math.abs(goRes.waveSeconds - tsSec) < 1e-4, `waveSeconds mismatch: TS=${tsSec} Go=${goRes.waveSeconds}`);
    assert.ok(Math.abs(goRes.spacing - tsSp) < 1e-9, `spacing mismatch: TS=${tsSp} Go=${goRes.spacing}`);
    assert.ok(Math.abs(goRes.score - tsSc) < 1e-9, `score mismatch: TS=${tsSc} Go=${goRes.score}`);
    assert.equal(goRes.cue, tsCue, `speakingCue mismatch: TS=${JSON.stringify(tsCue)} Go=${JSON.stringify(goRes.cue)}`);
  });

  test("Local mock HTTP parity: memory/embeddings.ts openAiEmbedder & voices/tts.go Speak", async () => {
    const fakeAudio = Buffer.from("ID3FAKEAUDIOBYTES");
    let seenEmbedBody: any = null;
    let seenTtsBody: any = null;

    const srv = http.createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (c) => chunks.push(c));
      req.on("end", () => {
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
        if (req.url === "/v1/embeddings") {
          seenEmbedBody = body;
          const inputs: string[] = Array.isArray(body.input) ? body.input : [body.input];
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(JSON.stringify({
            data: inputs.map((t, idx) => ({
              index: idx,
              embedding: [t.length / 10, idx + 0.5, 1.0],
            })),
          }));
          return;
        }
        if (req.url === "/v1/audio/speech") {
          seenTtsBody = body;
          res.writeHead(200, { "Content-Type": "audio/mpeg" });
          res.end(fakeAudio);
          return;
        }
        res.writeHead(404);
        res.end();
      });
    });

    await new Promise<void>((resolve) => srv.listen(0, "127.0.0.1", () => resolve()));
    const addr = srv.address() as { port: number };
    const base = `http://127.0.0.1:${addr.port}`;

    try {
      const texts = ["Kivotos cafe", "Sweets Club"];
      const tsEmb = openAiEmbedder({ baseUrl: base + "/v1", apiKey: () => "mock-key", model: "text-embedding-3-small" });
      const tsVecs = await tsEmb.embed(texts);

      const [goEmb, goTts] = await evalGoAsync([
        { op: "embedMock", args: { baseUrl: base + "/v1", apiKey: "mock-key", model: "text-embedding-3-small", texts } },
        { op: "ttsMock", args: { baseUrl: base, apiKey: "mock-key", voiceId: "kazusa-v1", text: "Hello Sensei" } },
      ]);

      assert.equal(goEmb.error, "");
      assert.equal(goEmb.vectors.length, tsVecs.length);
      for (let i = 0; i < tsVecs.length; i++) {
        assert.equal(goEmb.vectors[i].length, tsVecs[i].length);
        for (let j = 0; j < tsVecs[i].length; j++) {
          assert.ok(Math.abs(goEmb.vectors[i][j] - tsVecs[i][j]) < 1e-5, `embedding vector[${i}][${j}] mismatch`);
        }
      }
      assert.ok(seenEmbedBody && seenEmbedBody.model === "text-embedding-3-small");

      assert.equal(goTts.error, "");
      assert.equal(goTts.contentType, "audio/mpeg");
      assert.equal(Buffer.from(goTts.b64, "base64").toString("utf8"), fakeAudio.toString("utf8"));
      assert.deepEqual(seenTtsBody, { input: "Hello Sensei", voice: "kazusa-v1" });
    } finally {
      srv.close();
    }
  });

  test("taskman/notes.ts notesWithin + skills/character-skills.ts skillRevision match Go 1:1", () => {
    const notes = [
      { runId: "r1", at: 1000, text: "First old note" },
      { runId: "r2", at: 2000, text: "Second note" },
      { runId: "r3", at: 3000, text: "Newest note" },
    ];
    const copies = [{ owner: "world", file: "/w/shared/skills/baking/SKILL.md", description: "Bake cakes" }];
    const tsKept = notesWithin(notes, 25, (n) => n.text.length);
    const tsRev = skillRevision("baking", copies as any, "/w");

    const [goKept, goRev] = evalGo([
      { op: "taskmanNotesWithin", args: { notes, maxTokens: 25 } },
      { op: "skillRevision", args: { name: "baking", copies, cwd: "/w" } },
    ]);

    assert.deepEqual(goKept, tsKept, `notesWithin mismatch: TS=${JSON.stringify(tsKept)} Go=${JSON.stringify(goKept)}`);
    assert.equal(goRev, tsRev, `skillRevision mismatch: TS=${tsRev} Go=${goRev}`);
  });
});
