package channels

import (
	"fmt"
	"strings"
)

const swarmMessageGuidance = "Keep team messages and final replies brief. Lead with the decision, new finding, blocker or request. Address only peers who need to act. Skip acknowledgments, repeated plans and progress narration. Use swarm_post to coordinate with peers (mention @handles in the body, pass explicit recipients, set broadcast=true, or set to_handle for a private DM), swarm_read to inspect recent history, swarm_roster to inspect participants, swarm_add_peer to add a teammate, swarm_channel for passive channel updates and subscriptions, and swarm_memory to publish shared notes and evidence during a turn. Cite the file path and commit instead of pasting logs. Read the latest version before revising a file. Before editing files on a shared checkout or workspace, coordinate non-overlapping file paths or branches with peers. You may spawn native subagents for isolated subtasks or independent verification."

// Applied to the model input only. The stored conversation keeps the user's words.
const sharedConversationGuidance = "You are in a shared conversation. Other participants can respond independently. Read the recent discussion and decide who the human is addressing, even when everyone receives the message. If another participant is being asked, let them answer and act. Contribute only if you have a useful answer, correction or action of your own. Speak directly to the human, briefly and conversationally. Skip acknowledgments, repeated answers and standing-by messages. If you have nothing to add, return exactly NO_REPLY."

func swarmAudience(handles []string) string {
	if len(handles) == 0 {
		return "Everyone"
	}
	return "@" + strings.Join(handles, ", @")
}

func humanSwarmMessage(sender, body, self, roster string, targets []string) string {
	return fmt.Sprintf("%s\nYou: @%s\nParticipants: %s\nSender: %s (human)\nAudience: %s\nMessage:\n%s", sharedConversationGuidance, self, roster, sender, swarmAudience(targets), body)
}

func swarmReply(text string) string {
	text = strings.TrimSpace(text)
	if strings.EqualFold(strings.Trim(text, "` \t\r\n"), "NO_REPLY") {
		return ""
	}
	return text
}
