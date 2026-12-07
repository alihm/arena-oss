// Arena Contract 1.0 for TypeScript (arena plan P1.2 T01). The types in gen/ are generated from contract/openapi by
// `make gen`; this file only creates typed clients over them with openapi-fetch.
import createClient, { type Client } from "openapi-fetch";
import type { paths as AgentPaths, components as AgentComponents } from "./gen/agent.js";
import type { paths as ControlPaths, components as ControlComponents } from "./gen/control.js";

export type { AgentPaths, ControlPaths };
export type AgentSchemas = AgentComponents["schemas"];
export type ControlSchemas = ControlComponents["schemas"];
export type MatchContext = AgentSchemas["MatchContext"];
export type Hello = AgentSchemas["Hello"];
export type HelloReply = AgentSchemas["HelloReply"];
export type GameConfig = AgentSchemas["GameConfig"];

/** The agent API client a game uses. `agentUrl` is the value of AGENT_URL, such as http://fluxagent_app:7070. */
export function createAgentClient(agentUrl: string): Client<AgentPaths> {
  return createClient<AgentPaths>({ baseUrl: `${agentUrl}/v1` });
}

/** The control API client the agent (or a test) uses: `gameUrl` such as http://fluxgame_app:7071, with the slot secret. */
export function createControlClient(gameUrl: string, slotSecret: string): Client<ControlPaths> {
  return createClient<ControlPaths>({ baseUrl: `${gameUrl}/v1`, headers: { Authorization: `Bearer ${slotSecret}` } });
}
