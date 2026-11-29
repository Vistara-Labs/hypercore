import {readFileSync} from "node:fs";
import {Hypercore} from "./hypercore.ts";

const tokenFile = process.env.HYPERCORE_TOKEN_FILE;
if (!tokenFile) throw new Error("Set HYPERCORE_TOKEN_FILE");
const api = new Hypercore(readFileSync(tokenFile, "utf8"), Number(process.env.HYPERCORE_HTTP_PORT ?? 8002));
const vm = await api.create(process.env.HYPERCORE_RESTORE_POOL);
try {
  if (!(await api.list()).includes(vm)) throw new Error("Created VM missing");
  const result = await api.exec(vm, ["printf", "%s", "hypercore-ready"]);
  if (result.exitCode !== 0 || new TextDecoder().decode(result.stdout) !== "hypercore-ready" || result.stderr.length) {
    throw new Error("Guest marker or exit status mismatch");
  }
  const data = Uint8Array.of(0, 255, 10);
  const path = "/tmp/hypercore TS 'roundtrip'";
  await api.writeFile(vm, path, data);
  if (!Buffer.from(await api.readFile(vm, path)).equals(Buffer.from(data))) throw new Error("Binary file round trip failed");
  console.log("PASS TypeScript create, list, guest marker, binary write and read");
} finally {
  await api.delete(vm);
}
if ((await api.list()).includes(vm)) throw new Error("VM still present after delete");
console.log("PASS TypeScript delete");
