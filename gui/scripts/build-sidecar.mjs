// Cross-compiles luns-sidecar into build/sidecar/<os>/<arch>/, where electron-builder
// picks it up through extraResources (<os> is electron-builder's name: mac or linux).
//
// Usage: node scripts/build-sidecar.mjs [--os mac|linux] [arch...]
// The OS defaults to the host and the arch list to the host arch. Archs are x64 and arm64.
import { execFileSync } from "node:child_process";
import { mkdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "..", "..");
const goos = { mac: "darwin", linux: "linux" };
const goarch = { x64: "amd64", arm64: "arm64" };

// The packaged sidecar reports the app version from package.json; a make build sidecar reports "dev".
const version = JSON.parse(readFileSync(path.join(here, "..", "package.json"), "utf8")).version;
const ldflags = `-s -w -X github.com/NovelAI/luns/sidecar.Version=${version}`;

const args = process.argv.slice(2);
let os = process.platform === "darwin" ? "mac" : "linux";
const osFlag = args.indexOf("--os");
if (osFlag >= 0) {
  os = args[osFlag + 1];
  args.splice(osFlag, 2);
}
if (!goos[os]) throw new Error(`unknown --os ${os}, want mac or linux`);
const archs = args.length > 0 ? args : [process.arch === "arm64" ? "arm64" : "x64"];

for (const arch of archs) {
  if (!goarch[arch]) throw new Error(`unknown arch ${arch}, want x64 or arm64`);
  const outDir = path.join(here, "..", "build", "sidecar", os, arch);
  mkdirSync(outDir, { recursive: true });
  const out = path.join(outDir, "luns-sidecar");
  console.log(`go build GOOS=${goos[os]} GOARCH=${goarch[arch]} version=${version} -> ${out}`);
  execFileSync("go", ["build", "-trimpath", "-ldflags", ldflags, "-o", out, "./cmd/luns-sidecar"], {
    cwd: repo,
    stdio: "inherit",
    env: { ...process.env, GOOS: goos[os], GOARCH: goarch[arch], CGO_ENABLED: "0" },
  });
}
