"use strict";

const byId = id => document.getElementById(id);
const results = byId("results"), reader = byId("reader"), statusLine = byId("status");
const auth = byId("auth"), secret = byId("secret");
let active, serial = 0;

function reset() {
  active?.abort();
  reader.hidden = true;
  reader.replaceChildren();
  results.replaceChildren();
  byId("warnings").replaceChildren();
  statusLine.textContent = "";
}
function clearSession() {
  reset();
  secret.value = "";
  byId("query").value = "";
  byId("repo").value = "";
  byId("access").open = true;
}
auth.onchange = () => { clearSession(); secret.disabled = !auth.value; };
secret.oninput = reset;
byId("clear").onclick = clearSession;
window.addEventListener("pagehide", clearSession);

async function call(name, args, signal) {
  if (auth.value && !secret.value.trim()) throw Error("Enter your credential under Connection.");
  const headers = {"Content-Type":"application/json", Accept:"application/json, text/event-stream"};
  if (auth.value) headers[auth.value] = (auth.value === "Authorization" ? "Bearer " : "") + secret.value.trim();
  async function rpc(method, params, notify = false) {
    const id = notify ? undefined : ++serial;
    const response = await fetch("/mcp", {
      method:"POST", headers, signal, redirect:"error", credentials:"omit",
      body:JSON.stringify({jsonrpc:"2.0", id, method, params})
    });
    if (!response.ok) throw Error("MCP request failed (HTTP " + response.status + "). Check access and retry.");
    const session = response.headers.get("Mcp-Session-Id");
    if (session) headers["Mcp-Session-Id"] = session;
    if (notify) return;
    const body = await response.text();
    let message;
    if (response.headers.get("Content-Type")?.includes("text/event-stream")) {
      for (const line of body.split(/\r?\n/)) {
        if (!line.startsWith("data:")) continue;
        const event = JSON.parse(line.slice(5));
        if (event.id === id) { message = event; break; }
      }
    } else message = JSON.parse(body);
    if (!message || message.id !== id || message.error) throw Error("Invalid MCP response. Retry the request.");
    if (message.result.isError) throw Error(message.result.content?.[0]?.text || "Tool call failed.");
    return message.result;
  }
  const hello = await rpc("initialize", {protocolVersion:"2025-03-26", capabilities:{}, clientInfo:{name:"vedasila-web",version:"1"}});
  headers["MCP-Protocol-Version"] = hello.protocolVersion;
  await rpc("notifications/initialized", {}, true);
  return rpc("tools/call", {name, arguments:args});
}

function element(tag, text) {
  const el = document.createElement(tag);
  el.textContent = text;
  return el;
}
function showWarnings(meta) {
  const warnings = byId("warnings");
  if (meta.retrieval_mode === "fts_only") {
    warnings.append(element("p", "Embedding unavailable. Showing full-text-only results."));
  } else if (meta.degraded) {
    warnings.append(element("p", "Search is running in degraded mode."));
  }
  for (const [repo, state] of Object.entries(meta.source_status || {})) {
    if (state.status === "fresh") continue;
    const age = state.status === "stale" ? "Snapshot is stale." : "Snapshot freshness is unknown.";
    const poll = state.last_success ? " Last successful poll: " + state.last_success : "";
    warnings.append(element("p", repo + " — " + age + poll));
  }
}
function showError(error, signal) {
  if (signal.aborted) return;
  statusLine.textContent = error.message;
  byId("access").open = true;
}
async function read(hit, button) {
  active?.abort();
  active = new AbortController();
  const {signal} = active;
  reader.hidden = true;
  reader.replaceChildren();
  for (const row of results.children) row.setAttribute("aria-pressed", String(row === button));
  statusLine.textContent = "Reading the indexed revision…";
  try {
    const section = await call("read_section", hit.read_section, signal);
    if (signal.aborted) return;
    reader.append(element("strong",hit.path),element("small",hit.repo+" · "+hit.read_section.expected_revision));
    if (hit.applicability) reader.append(element("p",hit.applicability));
    reader.append(element("pre",section.content[0].text));
    statusLine.textContent = "Section loaded.";
    reader.hidden = false;
    reader.focus();
  } catch (error) { showError(error,signal); }
}

byId("search").onsubmit = async event => {
  event.preventDefault();
  reset();
  active = new AbortController();
  const {signal} = active;
  const args = {query:byId("query").value.trim(), k:10};
  if (!args.query) { statusLine.textContent = "Enter a query."; return; }
  const repo = byId("repo").value.trim();
  if (repo) args.repo = repo;
  statusLine.textContent = "Searching…";
  try {
    const response = await call(byId("scope").value,args,signal);
    if (signal.aborted) return;
    showWarnings(response.structuredContent);
    const hits = response.structuredContent.results || [];
    byId("access").open = false;
    statusLine.textContent = hits.length ? hits.length+" results" : "No matching documents.";
    for (const hit of hits) {
      const ref = hit.read_section;
      const button = element("button", hit.path);
      button.append(element("small",hit.repo+" · "+hit.category));
      if (ref?.expected_revision) {
        button.append(element("div",(ref.heading_path || ref.excerpt || "").slice(0,220)));
        button.onclick = () => read(hit,button);
      } else {
        button.disabled = true;
        button.append(element("small","No revision available. Run the search again later."));
      }
      results.append(button);
    }
  } catch (error) { showError(error,signal); }
};
