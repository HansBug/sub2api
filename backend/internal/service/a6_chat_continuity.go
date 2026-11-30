package service

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Newly registered protocols have no legacy pins to import. Both Lua lookup
// positions point to the same key scoped to the authenticated user and API key.
func (r *a6AccountRoute) explicitAffinity(kind, id string) a6AffinityKeys {
	pin := r.pinKey(kind, id)
	return a6AffinityKeys{keys: []string{pin}, legacy: []string{pin}, modes: "s"}
}

func a6ExplicitSessionHeader(c *gin.Context, names []string) (string, error) {
	for _, name := range names {
		values := c.Request.Header.Values(name)
		if len(values) > 1 {
			return "", errA6Continuity
		}
		if len(values) == 0 {
			continue
		}
		id := strings.TrimSpace(values[0])
		if len(id) > 1024 {
			return "", errA6Continuity
		}
		if id != "" {
			return id, nil
		}
	}
	return "", nil
}

// OpenAI's explicit session headers take precedence over the prompt cache key.
func a6OpenAIExplicitSession(c *gin.Context, body []byte) (id string, hasHeader bool, err error) {
	id, err = a6ExplicitSessionHeader(c, explicitOpenAIHeaderSessionNames)
	if err != nil || id != "" {
		return id, id != "", err
	}
	if v := gjson.GetBytes(body, "prompt_cache_key"); v.Exists() {
		id := strings.TrimSpace(v.String())
		if v.Type != gjson.String || len(id) > 1024 {
			return "", false, errA6Continuity
		}
		return id, false, nil
	}
	return "", false, nil
}

func a6ChatContinuity(c *gin.Context, r *a6AccountRoute, body []byte, sessionHash string) (a6AffinityKeys, error) {
	id, _, err := a6OpenAIExplicitSession(c, body)
	if err != nil {
		return a6AffinityKeys{}, err
	}
	if id != "" {
		return r.explicitAffinity("chat_session", id), nil
	}
	// Only a conversation with a first user turn has a meaningful content pin.
	// A shared system prompt, tools or model alone cannot identify a conversation.
	if sessionHash != "" && hasMeaningfulOpenAIContent(parseRawJSONView(body).Get(`messages.#(role=="user").content`)) {
		return a6AffinityKeys{softKey: r.pinKey("chat_content", sessionHash)}, nil
	}
	return a6AffinityKeys{}, nil
}
