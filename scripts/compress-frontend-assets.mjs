import fs from "node:fs";
import path from "node:path";
import zlib from "node:zlib";

const COMPRESSIBLE_EXTS = new Set([".js", ".css", ".mjs", ".svg", ".txt", ".xml"]);
const KEEP_PLAIN_BASENAMES = new Set(["index.html", "manifest.json", "lite-theme.json"]);
const MIN_BYTES = 1024;

function walk(dir, out = []) {
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      walk(full, out);
    } else if (entry.isFile()) {
      out.push(full);
    }
  }
  return out;
}

function shouldSkip(filePath) {
  const normalized = filePath.replace(/\\/g, "/").toLowerCase();
  // Keep static flag SVGs untouched.
  if (normalized.includes("/assets/flags/")) return true;
  const base = path.basename(normalized);
  if (KEEP_PLAIN_BASENAMES.has(base)) return true;
  const ext = path.extname(base);
  return !COMPRESSIBLE_EXTS.has(ext);
}

const targets = process.argv.slice(2);
if (targets.length === 0) {
  console.error("Usage: node compress-frontend-assets.mjs <dir> [<dir> ...]");
  process.exit(1);
}

let filesCompressed = 0;
let bytesBefore = 0;
let bytesAfter = 0;

for (const target of targets) {
  for (const file of walk(target)) {
    if (shouldSkip(file)) continue;
    const raw = fs.readFileSync(file);
    if (raw.length < MIN_BYTES) continue;
    const gz = zlib.gzipSync(raw, { level: 9 });
    if (gz.length >= raw.length * 0.9) continue;
    fs.writeFileSync(file + ".gz", gz);
    fs.unlinkSync(file);
    filesCompressed++;
    bytesBefore += raw.length;
    bytesAfter += gz.length;
  }
}

const savedKB = ((bytesBefore - bytesAfter) / 1024).toFixed(1);
console.log(
  `Precompressed ${filesCompressed} assets: ${(bytesBefore / 1024).toFixed(1)} KB -> ${(bytesAfter / 1024).toFixed(1)} KB (saved ${savedKB} KB)`,
);
