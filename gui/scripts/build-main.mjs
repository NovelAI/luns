// Bundles the Electron main process and preload script into out/.
import { build } from "esbuild";

const common = {
  bundle: true,
  platform: "node",
  format: "cjs",
  target: "node22",
  external: ["electron"],
  sourcemap: "linked",
  logLevel: "warning",
};

await build({ ...common, entryPoints: ["electron/main.ts"], outfile: "out/main.js" });
await build({ ...common, entryPoints: ["electron/preload.ts"], outfile: "out/preload.js" });
console.log("built out/main.js and out/preload.js");
