package agenticv1

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

type agentClient struct{ transport *transport }

var _ AgentAPI = (*agentClient)(nil)

func (c *agentClient) Create(ctx context.Context, req *CreateAgentRequest) (*Agent, error) {
	return jsonResult[Agent](ctx, c.transport, http.MethodPost, "/v1/agents", req, nil, http.StatusCreated)
}

func (c *agentClient) Get(ctx context.Context, req *GetAgentRequest) (*Agent, error) {
	return jsonResult[Agent](
		ctx,
		c.transport,
		http.MethodGet,
		"/v1/agents/"+url.PathEscape(req.ID),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *agentClient) List(ctx context.Context, req *ListAgentsRequest) (*Page[Agent], error) {
	return jsonResult[Page[Agent]](
		ctx,
		c.transport,
		http.MethodGet,
		withQuery("/v1/agents", req.PageOptions.query()),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *agentClient) Update(ctx context.Context, req *UpdateAgentRequest) (*Agent, error) {
	return jsonResult[Agent](
		ctx,
		c.transport,
		http.MethodPut,
		"/v1/agents/"+url.PathEscape(req.ID),
		req,
		nil,
		http.StatusOK,
	)
}

func (c *agentClient) Publish(ctx context.Context, req *PublishAgentRequest) (*AgentVersion, error) {
	return jsonResult[AgentVersion](
		ctx,
		c.transport,
		http.MethodPost,
		"/v1/agents/"+url.PathEscape(req.ID)+"/publish",
		req,
		nil,
		http.StatusOK,
	)
}

func (c *agentClient) GetVersion(ctx context.Context, req *GetAgentVersionRequest) (*AgentVersion, error) {
	return jsonResult[AgentVersion](
		ctx,
		c.transport,
		http.MethodGet,
		"/v1/agents/"+url.PathEscape(req.ID)+"/versions/"+strconv.FormatInt(req.Number, 10),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *agentClient) UpdateAgentRollout(
	ctx context.Context,
	req *UpdateAgentRolloutRequest,
) (*AgentRolloutResponse, error) {
	return jsonResult[AgentRolloutResponse](
		ctx,
		c.transport,
		http.MethodPut,
		"/v1/agents/"+url.PathEscape(req.ID)+"/rollout",
		req,
		nil,
		http.StatusOK,
	)
}
