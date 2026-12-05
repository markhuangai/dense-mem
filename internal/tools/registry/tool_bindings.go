package registry

func bindContractTool(tool Tool, deps Dependencies) Tool {
	tool = bindRememberTool(tool, deps)
	tool = bindSessionTool(tool, deps)
	tool = bindLifecycleTool(tool, deps)
	tool = bindRecallTool(tool, deps)
	tool = bindInventoryTool(tool, deps)
	tool = bindRecallFeedbackTool(tool, deps)
	return bindTraceTool(tool, deps)
}
