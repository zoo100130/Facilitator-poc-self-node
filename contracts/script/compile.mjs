// Compile contracts with solc-js (no network needed once `npm install solc@0.8.28` is done).
// Usage: SOLC_DIR=/path/with/node_modules node script/compile.mjs
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";
const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, "..");
const require = createRequire(path.join(process.env.SOLC_DIR || root, "package.json"));
const solc = require("solc");
const files = ["src/MockUSDC.sol", "src/vendor/X402BatchSettler.sol",
  "src/vendor/interfaces/IERC3009.sol", "src/vendor/interfaces/ISignatureTransfer.sol"];
const sources = {};
for (const f of files) sources[f] = { content: fs.readFileSync(path.join(root, f), "utf8") };
const input = { language: "Solidity", sources, settings: {
  optimizer: { enabled: true, runs: 200 }, evmVersion: "cancun",
  metadata: { appendCBOR: false, bytecodeHash: "none" },
  outputSelection: { "*": { "*": ["abi", "evm.bytecode.object"] } } } };
const out = JSON.parse(solc.compile(JSON.stringify(input), {
  import: (p) => ({ contents: fs.readFileSync(path.join(root, p), "utf8") }) }));
const errs = (out.errors || []).filter((e) => e.severity === "error");
if (errs.length) { console.error(errs.map((e) => e.formattedMessage).join("\n")); process.exit(1); }
fs.mkdirSync(path.join(root, "out"), { recursive: true });
for (const [file, name] of [["src/MockUSDC.sol", "MockUSDC"], ["src/vendor/X402BatchSettler.sol", "X402BatchSettler"]]) {
  const c = out.contracts[file][name];
  fs.writeFileSync(path.join(root, "out", name + ".json"),
    JSON.stringify({ abi: c.abi, bytecode: "0x" + c.evm.bytecode.object }, null, 1));
  console.log(name, "bytes", c.evm.bytecode.object.length / 2);
}
