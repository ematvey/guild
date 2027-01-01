package channels

import (
	"fmt"
	"strings"
)

type CollaborationInput struct {
	Action, ID, Title, Body, Target, ArtifactID, Kind, Evidence string
	Revision                                                    int64
	DependsOn                                                   []string
}

const swarmMessageGuidance = "Keep team messages and final replies brief. Lead with the decision, new finding, blocker or request. Address only peers who need to act. Skip acknowledgments, repeated plans and progress narration. Use swarm_channel for passive topic updates and subscriptions. Use swarm_files to publish shared notes and evidence during a turn. Cite the path and commit instead of pasting logs. Read the latest version before revising a file. Include essential details when needed to act."

const sharedWorkInstructions = swarmMessageGuidance + " For task_swarm_post choose recipients (peer handles), broadcast=true for everyone, or to_handle for one private DM. Body mentions do not route delivery. Only post when someone needs your input. End your turn when waiting. You remain available for messages."

// Applied to the model input only. The stored conversation keeps the user's words.
const sharedConversationGuidance = "You are in a shared conversation. Other participants can respond independently. Read the recent discussion and decide who the human is addressing, even when everyone receives the message. If another participant is being asked, let them answer and act. Do not change task state on their behalf. Contribute only if you have a useful answer, correction or action of your own. Speak directly to the human, briefly and conversationally. Skip acknowledgments, repeated answers and standing-by messages. If you have nothing to add, return exactly NO_REPLY."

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
