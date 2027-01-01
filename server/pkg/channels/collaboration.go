package channels

type CollaborationInput struct {
	Action, ID, Title, Body, Target, ArtifactID, Kind, Evidence string
	Revision                                                    int64
	DependsOn                                                   []string
}

const swarmMessageGuidance = "Keep team messages and final replies brief. Lead with the decision, new finding, blocker or request. Address only peers who need to act. Skip acknowledgments, repeated plans and progress narration. Link to detailed evidence or give a shared file path instead of pasting logs. Include essential details when needed to act."

const sharedWorkInstructions = swarmMessageGuidance + " For task_swarm_post choose recipients (peer handles), broadcast=true for everyone, or to_handle for one private DM. Body mentions do not route delivery. Only post when someone needs your input. End your turn when waiting. You remain available for messages."
