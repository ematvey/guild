package channels

type CollaborationInput struct {
	Action, ID, Title, Body, Target, ArtifactID, Kind, Evidence string
	Revision                                                    int64
	DependsOn                                                   []string
}

const sharedWorkInstructions = "Share plans, findings and blockers with task_swarm_post. Coordinate directly with peers by @handle. End your turn when waiting. You remain available for messages."
