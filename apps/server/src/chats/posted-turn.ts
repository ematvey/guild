/** The source recorded for system-posted Turns. */
export function postedTurnEntry(): { kind: string } {
  return { kind: "guild.posted-turn" };
}
