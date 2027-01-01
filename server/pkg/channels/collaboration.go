package channels

type CollaborationInput struct {
	Action, ID, Title, Body, Target, ArtifactID, Kind, Evidence string
	Revision                                                    int64
	DependsOn                                                   []string
}

const sharedWorkInstructions = "Use task_swarm_post for updates and task_swarm_collaborate for shared work, artifacts and decisions. Explain important decisions in the task timeline. Complete claimed work and resolve disputes before review."
