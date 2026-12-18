// A tiny ACP agent for the harness DOM pass. Speaks newline-delimited
// JSON-RPC on stdio: a thought, a plan, one edit it did not ask about,
// then an echo of the prompt. No model, no files, no network.
const readline = require("readline");

const rl = readline.createInterface({ input: process.stdin });

function send(v) {
  process.stdout.write(JSON.stringify(v) + "\n");
}

function update(u) {
  send({
    jsonrpc: "2.0",
    method: "session/update",
    params: { sessionId: "s", update: u },
  });
}

rl.on("line", (line) => {
  const raw = line.trim();
  if (raw === "") return;
  let msg;
  try {
    msg = JSON.parse(raw);
  } catch {
    return;
  }
  if (!msg || typeof msg.method !== "string") return;
  const id = msg.id;
  const params = msg.params || {};
  const reply = (result) => {
    if (id === undefined || id === null) return;
    send({ jsonrpc: "2.0", id, result });
  };
  switch (msg.method) {
    case "initialize":
      reply({
        protocolVersion: 1,
        agentInfo: { name: "Fake", version: "1.2.3" },
        agentCapabilities: { sessionCapabilities: { resume: {} } },
      });
      break;
    case "session/new":
      reply({
        sessionId: "ses_fake_1",
        configOptions: [
          {
            id: "model",
            category: "model",
            type: "select",
            currentValue: "opencode/big-pickle",
            options: [
              { value: "opencode/big-pickle", name: "OpenCode/Big Pickle" },
              { value: "opencode-go/kimi-k3", name: "OpenCode Go/Kimi K3" },
            ],
          },
        ],
      });
      break;
    case "session/resume":
      if (params.sessionId === "ses_fake_1") reply({});
      else send({ jsonrpc: "2.0", id, error: { code: -32000, message: "unknown session" } });
      break;
    case "session/prompt": {
      let prompt = "";
      const blocks = params.prompt;
      if (Array.isArray(blocks) && blocks[0] && typeof blocks[0].text === "string") {
        prompt = blocks[0].text;
      }
      update({
        sessionUpdate: "agent_thought_chunk",
        content: { type: "text", text: "hmm" },
      });
      update({
        sessionUpdate: "plan",
        entries: [{ content: "say it back", status: "completed" }],
      });
      update({
        sessionUpdate: "tool_call",
        toolCallId: "e1",
        title: "write",
        kind: "edit",
        status: "completed",
        rawInput: { path: "notes/x.txt" },
      });
      update({
        sessionUpdate: "agent_message_chunk",
        content: { type: "text", text: "echo: " + prompt },
      });
      reply({ stopReason: "end_turn" });
      break;
    }
    default:
      reply({});
  }
});
