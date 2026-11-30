package api

func init() {
	// B28.477: POST /v1/workspaces/{wsID}/agents/{agentID}/schedules/challenge, …/agents/schedules/{scheduleID}/challenge and
	// …/agents/schedules/{scheduleID}/resume/challenge — the challenges creating, loosening and resuming a schedule are
	// signed over, undocumented as the schedule routes they sign for are.
	undocumentedRoutes["B28.477"] = 3
}
