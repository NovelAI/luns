// Runs the Vite dev server and Electron against it. The sidecar comes from ../bin.
import { spawn } from "node:child_process";
import { createServer } from "vite";
import { execFileSync } from "node:child_process";

execFileSync(process.execPath, ["scripts/build-main.mjs"], { stdio: "inherit" });
const server = await createServer({ configFile: "vite.config.mts" });
await server.listen();
const url = server.resolvedUrls.local[0];
console.log(`vite dev server at ${url}`);

const electronBin = (await import("electron")).default;
const child = spawn(electronBin, ["."], { stdio: "inherit", env: { ...process.env, LUNS_DEV_URL: url } });
child.on("exit", async (code) => {
  await server.close();
  process.exit(code ?? 0);
});
for (const sig of ["SIGINT", "SIGTERM"]) process.on(sig, () => child.kill(sig));
