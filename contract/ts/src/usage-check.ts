// Compiled by `npm run build` (never run): proves the generated types support the calls a game and the agent make.
import { createAgentClient, createControlClient, type Hello } from "./index.js";

export async function usageCheck(): Promise<void> {
  const agent = createAgentClient("http://fluxagent_app:7070");
  const hello: Hello = { contract: "1.0", level: 1, capabilities: ["drain"] };
  const reply = await agent.POST("/hello", { body: hello });
  const level: number | undefined = reply.data?.level;
  const alloc = await agent.GET("/allocation", { params: { query: { wait: 30 } } });
  const port: number | undefined = alloc.data?.containerPort;
  const ended = await agent.POST("/match/ended", { body: { matchId: "m", reason: "completed" } });
  const next: "reset" | "exit" | "restart" | undefined = ended.data?.next;
  const control = createControlClient("http://fluxgame_app:7071", "secret");
  const health = await control.GET("/health");
  await control.POST("/rooms/{roomId}/kick", { params: { path: { roomId: "r1" } }, body: { playerId: "p" } });
  void [level, port, next, health.data?.status];
}
