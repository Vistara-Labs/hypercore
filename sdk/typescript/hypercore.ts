export type CommandResult = {
  exitCode: number;
  stdout: Uint8Array;
  stderr: Uint8Array;
};

const bytes = (value: string) => Uint8Array.from(atob(value), (char) => char.charCodeAt(0));

export class Hypercore {
  private readonly endpoint: string;
  private readonly token: string;

  constructor(token: string, port = 8002) {
    if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error("Invalid port");
    this.endpoint = `http://127.0.0.1:${port}/v1/`;
    this.token = token.trim();
  }

  private async request(method: string, path: string, body?: BodyInit, type = "application/json", collection = "vms") {
    const response = await fetch(this.endpoint + collection + path, {
      method, body, redirect: "error", signal: AbortSignal.timeout(130_000),
      headers: {Authorization: `Bearer ${this.token}`, "Content-Type": type},
    });
    if (!response.ok) throw new Error(`Hypercore HTTP ${response.status}: ${(await response.text()).trim()}`);
    return response;
  }

  async create(restorePool = ""): Promise<string> {
    return (await (await this.request("POST", "", JSON.stringify({restore_pool: restorePool}))).json()).id;
  }

  async createGroup(count: number, restorePool = ""): Promise<string[]> {
    const body = JSON.stringify({count, restore_pool: restorePool});
    return (await (await this.request("POST", "", body, "application/json", "groups")).json()).ids;
  }

  async list(): Promise<string[]> {
    return (await (await this.request("GET", "")).json()).ids;
  }

  async exec(id: string, argv: string[]): Promise<CommandResult> {
    const data = await (await this.request("POST", `/${encodeURIComponent(id)}/exec`, JSON.stringify({argv}))).json();
    return {exitCode: data.exit_code, stdout: bytes(data.stdout), stderr: bytes(data.stderr)};
  }

  async writeFile(id: string, path: string, data: Uint8Array): Promise<void> {
    await this.request("PUT", `/${encodeURIComponent(id)}/files?${new URLSearchParams({path})}`, new Uint8Array(data), "application/octet-stream");
  }

  async readFile(id: string, path: string): Promise<Uint8Array> {
    const response = await this.request("GET", `/${encodeURIComponent(id)}/files?${new URLSearchParams({path})}`);
    return new Uint8Array(await response.arrayBuffer());
  }

  async delete(id: string): Promise<void> {
    await this.request("DELETE", `/${encodeURIComponent(id)}`);
  }
}
