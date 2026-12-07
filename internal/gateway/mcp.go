package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tool is the MCP tool of an operation: its definition, with annotations
// from the operation's effect, and a handler that calls it through the
// invoker. Input errors and handler errors are tool results with isError,
// so the model reads them; an invalid output is a protocol error.
func (g *Gateway) tool(r route) (*mcp.Tool, mcp.ToolHandler) {
	op := r.op
	destructive, openWorld := op.Effect.Destructive, op.Effect.OpenWorld
	def := &mcp.Tool{
		Name:        op.Name,
		Title:       op.Title,
		Description: op.Description,
		Annotations: &mcp.ToolAnnotations{
			Title:           op.Title,
			ReadOnlyHint:    op.Effect.ReadOnly,
			DestructiveHint: &destructive,
			IdempotentHint:  op.Effect.Idempotent,
			OpenWorldHint:   &openWorld,
		},
		InputSchema: op.Input,
	}
	def.OutputSchema = op.Output
	if op.IsFile() { // the file is content; structured output describes it
		def.OutputSchema = api.FileInfoSchema
	}
	h := func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		out, text, err := g.invoker.Invoke(ctx, api.Call{
			Op: op, Owner: r.owner, Caller: g.callerOf(req), Args: req.Params.Arguments,
			Transport: api.TransportMCP, Method: "tools/call",
		})
		if errors.Is(err, api.ErrOutput) {
			return nil, err
		}
		res := &mcp.CallToolResult{}
		if err != nil {
			res.SetError(err)
			return res, nil
		}
		if op.IsFile() {
			f, err := api.FileOf(out)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", api.ErrOutput, err)
			}
			res.StructuredContent, res.Content = f.FileInfo, []mcp.Content{&mcp.TextContent{Text: f.Summary()}, fileContent(f)}
			return res, nil
		}
		if text == "" {
			text = string(out)
		}
		res.StructuredContent, res.Content = out, []mcp.Content{&mcp.TextContent{Text: text}}
		return res, nil
	}
	return def, h
}

// fileContent is a file as MCP content: images and audio as such, anything
// else as an embedded resource.
func fileContent(f api.File) mcp.Content {
	switch f.MediaClass() {
	case "image":
		return &mcp.ImageContent{Data: f.Data, MIMEType: f.MIMEType}
	case "audio":
		return &mcp.AudioContent{Data: f.Data, MIMEType: f.MIMEType}
	}
	return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "middlebird://files/" + url.PathEscape(f.Name), MIMEType: f.MIMEType, Blob: f.Data}}
}
