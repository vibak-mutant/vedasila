package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

func addWorkspaceTools(mcpServer *server.MCPServer, workspaces *catalog.Service, keys *personalkey.Service, idx *indexer.Indexer) {
	mcpServer.AddTool(mcp.NewTool("create_workspace",
		mcp.WithDescription("Register a separate workspace and one Git source. Returns both IDs and the current indexing state. Repeat the same request to check whether the index is ready."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Workspace display name")),
		mcp.WithString("url", mcp.Required(), mcp.Description("HTTPS or SSH Git repository address without credentials")),
		mcp.WithString("branch", mcp.DefaultString("main")),
		mcp.WithString("folder", mcp.Description("Documents folder from the Git root. Empty means the root.")),
		mcp.WithIdempotentHintAnnotation(true),
	), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		principal, ok := personalkey.FromContext(ctx)
		if !ok || !principal.Allows("create_workspace") {
			return mcp.NewToolResultError("this personal key does not allow creating workspaces"), nil
		}
		data := catalog.Request{Branch: "main"}
		for _, field := range []struct {
			name  string
			value *string
		}{
			{"name", &data.Name}, {"url", &data.URL}, {"branch", &data.Branch}, {"folder", &data.Folder},
		} {
			if value, exists := request.GetArguments()[field.name]; exists {
				str, ok := value.(string)
				if !ok {
					return mcp.NewToolResultError(field.name + " must be a string"), nil
				}
				*field.value = strings.TrimSpace(str)
			}
		}
		entry, err := workspaces.CreateFromMCP(ctx, keys, principal, data)
		if err != nil {
			var field *catalog.FieldError
			if errors.As(err, &field) && field.Code == catalog.CodeOverlap {
				return mcp.NewToolResultError("the folder overlaps a source registered in another workspace"), nil
			}
			return mcp.NewToolResultError(err.Error()), nil
		}
		state := "pending"
		switch {
		case entry.Suspended != "":
			state = "suspended"
		case entry.PollCode != "":
			state = "failed"
		case entry.Polled && !idx.FirstPassPending(ctx, entry.Source):
			state = "ready"
		}
		result := mcp.NewToolResultText(fmt.Sprintf("Workspace %s registered with source %s. Indexing: %s.", entry.WorkspaceID, entry.Source, state))
		answer := map[string]any{
			"workspace_id": entry.WorkspaceID, "source_id": entry.Source,
			"registration_state": "registered", "indexing_state": state,
		}
		if entry.PollCode != "" {
			answer["indexing_error"] = entry.PollCode
		}
		result.StructuredContent = answer
		return result, nil
	})
	mcpServer.AddTool(mcp.NewTool("delete_workspace",
		mcp.WithDescription("Remove a workspace registered through the catalog. This removes access through the workspace without modifying its Git repository."),
		mcp.WithString("workspace_id", mcp.Required(), mcp.Description("ID from list_workspaces or create_workspace")),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		principal, ok := personalkey.FromContext(ctx)
		if !ok || !principal.Allows("delete_workspace") {
			return mcp.NewToolResultError("this personal key does not allow deleting workspaces"), nil
		}
		id, err := request.RequireString("workspace_id")
		if err != nil {
			return mcp.NewToolResultError("workspace_id is required"), nil
		}
		if err := workspaces.DeleteFromMCP(ctx, keys, principal, id); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result := mcp.NewToolResultText("Workspace " + id + " deleted.")
		result.StructuredContent = map[string]any{"workspace_id": id, "registration_state": "deleted"}
		return result, nil
	})
}
