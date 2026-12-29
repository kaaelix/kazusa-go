import test, { describe, before, after } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

import * as Client from "../../kazusa-ref/packages/client/src/index.ts";

const GO_ROOT = "/root/.gemini/antigravity-cli/scratch/kazusa-go";
const KAZUSA_BIN = path.join(GO_ROOT, "bin/kazusa");
const TEST_PORT = 19883;
const BASE = `http://127.0.0.1:${TEST_PORT}`;
const OWNER_TOKEN = "isolated-wave4-token";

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
  return { status: r.status, text, json, buf };
}

describe("Wave 4 E2E Parity: Messaging Idempotency, Huddles, Open Groups, Friends & Sent Pictures", () => {
  let tmpRoot = "";
  let proc: ReturnType<typeof spawn> | null = null;

  before(async () => {
    tmpRoot = path.join("/root/.cache", `kazusa-ts-w4-${Date.now()}-${process.pid}`);
    const tmpData = path.join(tmpRoot, "data");
    const tmpWiki = path.join(tmpRoot, "world/shared/wiki");
    const tmpWS = path.join(tmpRoot, "world/workspaces");
    fs.mkdirSync(path.join(tmpWiki, "entities/characters"), { recursive: true });
    fs.mkdirSync(path.join(tmpWiki, "entities/places"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "alice/wiki/people"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "bob/wiki/people"), { recursive: true });
    fs.mkdirSync(path.join(tmpWS, "carol/wiki/people"), { recursive: true });
    fs.mkdirSync(tmpData, { recursive: true });

    fs.writeFileSync(path.join(tmpRoot, "world/package.json"), JSON.stringify({
      name: "wave4-world",
      displayName: "Wave 4 Messaging World",
      kazusa: {
        systemAgent: "arona",
        config: { user: { id: "user:sensei", name: "Sensei" } },
      },
    }));
    fs.writeFileSync(path.join(tmpWiki, "entities/places/cafe.md"), `---\nplace_id: cafe\nname: "Cafe"\n---\n# Cafe\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/arona.md"), `---\nname: "Arona"\n---\n# Arona\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/alice.md"), `---\nname: "Alice"\nhome: cafe\n---\n# Alice\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/bob.md"), `---\nname: "Bob"\nhome: cafe\n---\n# Bob\n`);
    fs.writeFileSync(path.join(tmpWiki, "entities/characters/carol.md"), `---\nname: "Carol"\nhome: cafe\n---\n# Carol\n`);
    fs.writeFileSync(path.join(tmpWS, "alice/wiki/people/bob.md"), `---\nname: "Bob"\nlearned: "always known"\n---\n# Bob\n`);
    fs.writeFileSync(path.join(tmpWS, "bob/wiki/people/alice.md"), `---\nname: "Alice"\nlearned: "always known"\n---\n# Alice\n`);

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
    throw new Error("Wave 4 kazusa-go did not start");
  });

  after(async () => {
    if (proc) {
      proc.kill("SIGTERM");
      await new Promise((r) => setTimeout(r, 200));
    }
    if (tmpRoot && fs.existsSync(tmpRoot)) fs.rmSync(tmpRoot, { recursive: true, force: true });
  });

  test("messaging/friends-route.test.ts: friend request ask -> accept -> blocks non-friend DM first", async () => {
    assert.equal((await req("POST", "/kazusa/player", { characterId: "alice" })).status, 200);

    // alice and carol are NOT friends initially -> DM must fail (400)
    const blocked = await req("POST", "/kazusa/send", {
      requestId: "nf-dm-1",
      members: ["carol"],
      text: "Can I DM a stranger?",
    });
    assert.equal(blocked.status, 400, `expected non-friend DM blocked 400, got ${blocked.status}: ${blocked.text}`);

    // alice asks carol -> asked
    const ask = await req("POST", "/kazusa/friends/manage", { actor: "alice", who: "carol", action: "add" });
    assert.equal(ask.status, 200, `friend ask failed: ${ask.text}`);
    assert.equal(ask.json.change, "asked");

    // carol accepts alice -> accepted
    const acc = await req("POST", "/kazusa/friends/manage", { actor: "carol", who: "alice", action: "add" });
    assert.equal(acc.status, 200, `friend accept failed: ${acc.text}`);
    assert.equal(acc.json.change, "accepted");

    // Now alice can DM carol!
    const okDm = await req("POST", "/kazusa/send", {
      requestId: "fr-dm-1",
      members: ["carol"],
      text: "Now we are friends!",
    });
    assert.equal(okDm.status, 200, `friend DM failed: ${okDm.text}`);
  });

  test("messaging/register.test.ts: idempotent requestId replay + sequential messages in same group", async () => {
    const s1 = await req("POST", "/kazusa/send", {
      requestId: "idemp-1",
      members: ["bob", "carol"],
      title: "Study Group",
      text: "Hello Study Group!",
    });
    assert.equal(s1.status, 200, `group create failed: ${s1.text}`);
    assert.ok(Client.SendResponseSchema.safeParse(s1.json).success, `SendResponseSchema failed: ${s1.text}`);

    // Exact retry with same requestId must replay the exact same message (idempotent)
    const retry = await req("POST", "/kazusa/send", {
      requestId: "idemp-1",
      members: ["bob", "carol"],
      title: "Study Group",
      text: "Hello Study Group!",
    });
    assert.equal(retry.status, 200);
    assert.equal(retry.json.chatId, s1.json.chatId);
    assert.equal(retry.json.message.id, s1.json.message.id);
    assert.equal(retry.json.message.sequence, s1.json.message.sequence);

    // Follow-up in same conversation increments sequence
    const next = await req("POST", "/kazusa/send", {
      requestId: "idemp-2",
      sessionKey: s1.json.sessionKey,
      text: "Second message in Study Group",
    });
    assert.equal(next.status, 200, `follow-up send failed: ${next.text}`);
    assert.equal(next.json.chatId, s1.json.chatId);
    assert.ok(next.json.message.sequence > s1.json.message.sequence);

    // Messages history matches MessagesResponseSchema
    const hist = await req("GET", `/kazusa/messages?chatId=${encodeURIComponent(s1.json.chatId)}`);
    assert.equal(hist.status, 200);
    assert.ok(Client.MessagesResponseSchema.safeParse(hist.json).success, `MessagesResponseSchema failed: ${hist.text}`);
    assert.equal(hist.json.messages.length, 2);
  });

  test("Open group, joinable toggle, join, add/remove members & in-person huddle aloud", async () => {
    // Open group
    const og = await req("POST", "/kazusa/chats/open", { title: "Open Lounge" });
    assert.equal(og.status, 200, `open group failed: ${og.text}`);
    assert.ok(Client.OpenGroupResponseSchema.safeParse(og.json).success, `OpenGroupResponseSchema failed: ${og.text}`);

    // Toggle joinable setting
    const st = await req("POST", "/kazusa/chats/settings", { chatId: og.json.chatId, joinable: true });
    assert.equal(st.status, 200, `chats/settings failed: ${st.text}`);

    // Join the open group as alice
    const jn = await req("POST", "/kazusa/chats/manage", {
      action: "join",
      sessionKey: `agent:alice:chat:${og.json.chatId}`,
    });
    assert.equal(jn.status, 200, `join open group failed: ${jn.text}`);
    assert.ok(Client.ManageChatResponseSchema.safeParse(jn.json).success);
    assert.ok(jn.json.chat.members.includes("alice"));

    // Add bob, then remove bob
    const addM = await req("POST", "/kazusa/chats/manage", {
      action: "add_members",
      sessionKey: jn.json.chat.sessionKey,
      members: ["bob"],
    });
    assert.equal(addM.status, 200, `add_members failed: ${addM.text}`);
    assert.ok(addM.json.chat.members.includes("bob"));

    const remM = await req("POST", "/kazusa/chats/manage", {
      action: "remove_members",
      sessionKey: jn.json.chat.sessionKey,
      members: ["bob"],
    });
    assert.equal(remM.status, 200, `remove_members failed: ${remM.text}`);
    assert.ok(!remM.json.chat.members.includes("bob"));

    // Place alice & bob at cafe, speak aloud -> creates huddle
    assert.equal((await req("POST", "/kazusa/move", { placeId: "cafe" })).status, 200);
    const hud = await req("POST", "/kazusa/send", {
      requestId: "hud-1",
      aloud: true,
      text: "Anyone want cake?",
    });
    assert.equal(hud.status, 200, `aloud huddle send failed: ${hud.text}`);
    assert.ok(hud.json.chatId.startsWith("huddle:"), `expected huddle chatId, got ${hud.json.chatId}`);
  });

  test("messaging/picture-route.test.ts: sent-picture/upload -> GET sent-picture -> sent-picture/send", async () => {
    const tinyPng = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==", "base64");
    const up = await fetch(BASE + "/kazusa/sent-picture/upload", {
      method: "POST",
      headers: {
        Authorization: `Bearer ${OWNER_TOKEN}`,
        "Content-Type": "image/png",
      },
      body: tinyPng,
    });
    const upText = await up.text();
    assert.equal(up.status, 200, `sent-picture/upload failed: ${upText}`);
    const upJson = JSON.parse(upText);
    assert.ok(Client.SentPictureUploadResponseSchema.safeParse(upJson).success, `SentPictureUploadResponseSchema failed: ${upText}`);

    // Fetch uploaded picture bytes
    const getPic = await req("GET", `/kazusa/sent-picture?id=${encodeURIComponent(upJson.id)}`);
    assert.equal(getPic.status, 200, `GET sent-picture failed: ${getPic.text}`);
    assert.ok(getPic.buf.length > 20);

    // Send picture into DM with bob
    const sent = await req("POST", "/kazusa/sent-picture/send", {
      requestId: "pic-send-1",
      picture: upJson.id,
      caption: "Look at this cake!",
      members: ["bob"],
    });
    assert.equal(sent.status, 200, `sent-picture/send failed: ${sent.text}`);
    assert.ok(Client.SentPictureSendResponseSchema.safeParse(sent.json).success, `SentPictureSendResponseSchema failed: ${sent.text}`);

    assert.equal((await req("POST", "/kazusa/player/release", { characterId: "alice" })).status, 200);
  });
});
