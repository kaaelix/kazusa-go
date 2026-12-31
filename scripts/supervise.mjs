#!/usr/bin/env node
/**
 * Dual-repo supervisor for Kazusa:
 * - Runs the Go backend (`kazusa-go/bin/kazusa`)
 * - Runs the upstream Next.js frontend (`kazusa-ref/apps/web`) with `KAZUSA_SUPERVISED=1`
 *
 * When the owner clicks Update in Settings -> Updates, Next.js writes
 * `<web-root>/.update/pending.json` via upstream `scripts/update.mjs`.
 * This supervisor detects it, stops both processes, applies:
 *   1. Frontend update from upstream (`f1yingbanana/kazusa`) + Next.js production build
 *   2. Backend update from our Go repo (`kaaelix/kazusa-go`) + `CGO_ENABLED=0 go build`
 * and restarts both processes without modifying any file in the upstream web repo.
 */
import { execFileSync, spawn } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  readFileSync,
  renameSync,
  rmSync,
} from "node:fs";
import net from "node:net";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const IS_WIN = process.platform === "win32";
const GO_ROOT = path.resolve(
  process.env.KAZUSA_GO_DIR ||
    path.resolve(path.dirname(fileURLToPath(import.meta.url)), ".."),
);
function defaultWebRoot() {
  const envDir = process.env.KAZUSA_WEB_DIR || process.env.KAZUSA_REF_DIR;
  if (envDir) return path.resolve(envDir);
  for (const name of ["kazusa", "kazusa-ref"]) {
    const candidate = path.resolve(GO_ROOT, "..", name);
    if (existsSync(path.join(candidate, "apps", "web"))) return candidate;
  }
  return path.resolve(GO_ROOT, "..", "kazusa");
}
const WEB_ROOT = defaultWebRoot();
const WEB_APP_DIR = path.join(WEB_ROOT, "apps", "web");
const WEB_HOST = process.env.KAZUSA_WEB_HOST || "127.0.0.1";
const WEB_PORT = Number(process.env.KAZUSA_WEB_PORT || "3000");
const GO_REMOTE = process.env.KAZUSA_GO_REMOTE || "origin";
const GO_BRANCH = process.env.KAZUSA_GO_BRANCH || "main";
const POLL_MS = 500;
const STOP_TIMEOUT_MS = 15_000;

const PENDING_FILE = path.join(WEB_ROOT, ".update", "pending.json");
const REINSTALL_FILE = path.join(WEB_ROOT, ".update", "reinstall");
const NEXT_BIN = path.join(
  WEB_ROOT,
  "node_modules",
  "next",
  "dist",
  "bin",
  "next",
);
const GO_BIN = path.join(GO_ROOT, "bin", IS_WIN ? "kazusa.exe" : "kazusa");

function log(msg) {
  const ts = new Date().toISOString().slice(11, 19);
  console.log(`[supervise ${ts}] ${msg}`);
}

function parseEnvFile(filePath) {
  if (!existsSync(filePath)) return {};
  const out = {};
  const raw = readFileSync(filePath, "utf8");
  for (const line of raw.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const eq = trimmed.indexOf("=");
    if (eq <= 0) continue;
    let key = trimmed.slice(0, eq).trim();
    if (key.startsWith("export ")) key = key.slice(7).trim();
    let val = trimmed.slice(eq + 1).trim();
    if (
      (val.startsWith('"') && val.endsWith('"')) ||
      (val.startsWith("'") && val.endsWith("'"))
    ) {
      val = val.slice(1, -1);
    }
    out[key] = val;
  }
  return out;
}

function isListening(port, host = "127.0.0.1") {
  return new Promise((resolve) => {
    const sock = net.createConnection({ port, host });
    sock.setTimeout(500);
    sock.once("connect", () => {
      sock.destroy();
      resolve(true);
    });
    sock.once("timeout", () => {
      sock.destroy();
      resolve(false);
    });
    sock.once("error", () => resolve(false));
  });
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function runCmd(cmd, args, opts = {}) {
  return execFileSync(cmd, args, {
    stdio: "inherit",
    ...opts,
  });
}

function tryCapture(cmd, args, cwd) {
  try {
    return execFileSync(cmd, args, {
      cwd,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    }).trim();
  } catch {
    return null;
  }
}

function buildGoBackend() {
  const tmpDir = path.join(GO_ROOT, ".cache", "go-tmp");
  mkdirSync(tmpDir, { recursive: true });
  mkdirSync(path.join(GO_ROOT, "bin"), { recursive: true });
  const staged = `${GO_BIN}.new`;
  try {
    log("Building Go backend (CGO_ENABLED=0)...");
    runCmd("go", ["build", "-o", staged, "./cmd/kazusa"], {
      cwd: GO_ROOT,
      env: {
        ...process.env,
        CGO_ENABLED: "0",
        GOTMPDIR: tmpDir,
      },
    });
    renameSync(staged, GO_BIN);
    log("Go backend built.");
  } finally {
    rmSync(staged, { force: true });
    rmSync(tmpDir, { recursive: true, force: true });
  }
}

function updateGoBackend() {
  const dirty = tryCapture(
    "git",
    ["status", "--porcelain", "--untracked-files=no"],
    GO_ROOT,
  );
  if (dirty === null) {
    log("Skipping Go git pull (not a git repo).");
    if (!existsSync(GO_BIN)) buildGoBackend();
    return;
  }
  const before = tryCapture("git", ["rev-parse", "HEAD"], GO_ROOT);
  if (dirty !== "") {
    log(
      "Go repo has uncommitted tracked changes; skipping git pull (keeping local build).",
    );
  } else {
    try {
      log(`Updating Go backend from ${GO_REMOTE}/${GO_BRANCH}...`);
      runCmd("git", ["fetch", GO_REMOTE, GO_BRANCH], { cwd: GO_ROOT });
      runCmd("git", ["merge", "--ff-only", `${GO_REMOTE}/${GO_BRANCH}`], {
        cwd: GO_ROOT,
      });
    } catch (err) {
      log(`Go backend git update failed (continuing with current build): ${err.message}`);
    }
  }
  const after = tryCapture("git", ["rev-parse", "HEAD"], GO_ROOT);
  if (!existsSync(GO_BIN) || (before && after && before !== after)) {
    try {
      buildGoBackend();
    } catch (err) {
      log(`Go backend build failed (keeping previous binary if present): ${err.message}`);
    }
  } else {
    log("Go backend is already up to date.");
  }
}

function buildNextFrontend() {
  log("Building Next.js production bundle (@kazusa/web)...");
  runCmd("npm", ["--workspace", "@kazusa/web", "run", "build"], {
    cwd: WEB_ROOT,
    shell: IS_WIN,
  });
  log("Next.js build complete.");
}

async function applyFrontendUpdate() {
  const updaterUrl = pathToFileURL(
    path.join(WEB_ROOT, "scripts", "update.mjs"),
  ).href;
  // Cache-bust query so each cycle loads the latest updater module on disk.
  const updater = await import(`${updaterUrl}?t=${Date.now()}`);
  const result = updater.applyPending(WEB_ROOT);
  if (result) {
    if (result.ok) {
      log(`Frontend updated to ${result.version}.`);
    } else if (result.applied) {
      log(
        `Frontend updated to ${result.version}, but npm ci failed: ${result.error}`,
      );
    } else {
      log(`Frontend update to ${result.version} failed: ${result.error}`);
    }
  }
  updater.clearTrash(WEB_ROOT);

  if (existsSync(REINSTALL_FILE) || !existsSync(NEXT_BIN)) {
    log("Installing frontend dependencies (npm ci)...");
    runCmd("npm", ["ci", "--no-audit", "--no-fund"], {
      cwd: WEB_ROOT,
      shell: IS_WIN,
    });
    rmSync(REINSTALL_FILE, { force: true });
  }

  const buildId = path.join(WEB_APP_DIR, ".next", "BUILD_ID");
  if ((result && result.ok) || !existsSync(buildId)) {
    buildNextFrontend();
  }
}

async function stopChild(name, child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  log(`Stopping ${name} (pid ${child.pid})...`);
  const exited = new Promise((resolve) => child.once("exit", resolve));
  try {
    child.kill("SIGTERM");
  } catch {
    return;
  }
  const timer = setTimeout(() => {
    if (child.exitCode === null && child.signalCode === null) {
      log(`${name} did not exit in ${STOP_TIMEOUT_MS}ms; sending SIGKILL.`);
      try {
        child.kill("SIGKILL");
      } catch {
        // ignore
      }
    }
  }, STOP_TIMEOUT_MS);
  timer.unref();
  await exited;
  clearTimeout(timer);
}

if (process.argv.includes("--check")) {
  console.log(
    JSON.stringify(
      {
        goRoot: GO_ROOT,
        webRoot: WEB_ROOT,
        goBinExists: existsSync(GO_BIN),
        nextBinExists: existsSync(NEXT_BIN),
        pendingExists: existsSync(PENDING_FILE),
        webHost: WEB_HOST,
        webPort: WEB_PORT,
      },
      null,
      2,
    ),
  );
  process.exit(0);
}

let shutdownRequested = false;
let activeBackend = null;
let activeFrontend = null;

async function handleShutdown(sig) {
  if (shutdownRequested) return;
  shutdownRequested = true;
  log(`Received ${sig}; shutting down...`);
  await Promise.all([
    stopChild("frontend", activeFrontend),
    stopChild("backend", activeBackend),
  ]);
  process.exit(0);
}

process.on("SIGINT", () => void handleShutdown("SIGINT"));
process.on("SIGTERM", () => void handleShutdown("SIGTERM"));

async function runCycle() {
  if (existsSync(PENDING_FILE)) {
    log("Applying staged update before startup...");
    await applyFrontendUpdate();
    updateGoBackend();
  }
  if (!existsSync(GO_BIN)) {
    buildGoBackend();
  }
  if (!existsSync(path.join(WEB_APP_DIR, ".next", "BUILD_ID"))) {
    buildNextFrontend();
  }

  const goEnv = {
    ...process.env,
    ...parseEnvFile(path.join(GO_ROOT, ".env.local")),
  };
  const goPort = Number(goEnv.KAZUSA_PORT || "18789");

  const webEnv = {
    ...process.env,
    ...parseEnvFile(path.join(WEB_APP_DIR, ".env.local")),
    // Tells upstream `scripts/update.mjs` that a supervisor can apply staged updates.
    KAZUSA_SUPERVISED: "1",
  };

  log(`Starting Go backend on :${goPort}...`);
  const backend = spawn(GO_BIN, [], {
    cwd: GO_ROOT,
    env: goEnv,
    stdio: "inherit",
  });
  activeBackend = backend;

  // Wait briefly for Go backend port before starting Next.js.
  for (let i = 0; i < 40; i++) {
    if (shutdownRequested || backend.exitCode !== null) break;
    if (await isListening(goPort)) break;
    await sleep(250);
  }

  if (shutdownRequested) return "exit";
  if (backend.exitCode !== null) {
    log(`Go backend exited early with code ${backend.exitCode}; retrying in 3s.`);
    await sleep(3000);
    return "restart";
  }

  log(`Starting Next.js frontend on ${WEB_HOST}:${WEB_PORT} (KAZUSA_SUPERVISED=1)...`);
  const frontend = spawn(
    process.execPath,
    [NEXT_BIN, "start", "--hostname", WEB_HOST, "--port", String(WEB_PORT)],
    {
      cwd: WEB_APP_DIR,
      env: webEnv,
      stdio: "inherit",
    },
  );
  activeFrontend = frontend;

  return await new Promise((resolve) => {
    let settled = false;
    let updateSeen = false;
    const finish = (reason) => {
      if (settled) return;
      settled = true;
      clearInterval(watcher);
      resolve(reason);
    };

    const watcher = setInterval(() => {
      if (shutdownRequested) {
        finish("exit");
        return;
      }
      if (!existsSync(PENDING_FILE)) return;
      // Wait one poll so Next.js finishes returning HTTP 200 for POST /update.
      if (!updateSeen) {
        updateSeen = true;
        return;
      }
      log("Detected staged update (.update/pending.json); stopping for update...");
      finish("update");
    }, POLL_MS);

    backend.once("exit", (code, sig) => {
      if (!settled && !shutdownRequested) {
        log(`Go backend exited (code=${code}, sig=${sig}); restarting stack...`);
        finish("crash");
      }
    });
    frontend.once("exit", (code, sig) => {
      if (!settled && !shutdownRequested) {
        log(`Next.js frontend exited (code=${code}, sig=${sig}); restarting stack...`);
        finish("crash");
      }
    });
  });
}

async function main() {
  if (!existsSync(WEB_APP_DIR)) {
    console.error(`Frontend directory not found: ${WEB_APP_DIR}`);
    process.exit(1);
  }
  log(`Supervisor ready (Go: ${GO_ROOT}, Web: ${WEB_ROOT})`);
  while (!shutdownRequested) {
    const reason = await runCycle();
    await Promise.all([
      stopChild("frontend", activeFrontend),
      stopChild("backend", activeBackend),
    ]);
    activeFrontend = null;
    activeBackend = null;
    if (reason === "exit" || shutdownRequested) break;
    if (reason === "update") {
      try {
        await applyFrontendUpdate();
      } catch (err) {
        log(`Frontend update error: ${err.message}`);
      }
      updateGoBackend();
      continue;
    }
    if (reason === "crash") {
      await sleep(2000);
    }
  }
}

await main();
