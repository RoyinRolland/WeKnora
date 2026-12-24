package support

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	xhtml "golang.org/x/net/html"
)

var _ datasource.Connector = (*Connector)(nil)
var _ datasource.StreamingConnector = (*Connector)(nil)

const connectorType = "support"

type Connector struct{}

type Config struct {
	BaseURL        string
	ProductLineIDs []string
	AuthSessionID  string
	PageSize       int
}

type cursorState struct {
	Version      int                          `json:"version"`
	ProductLines map[string]productLineCursor `json:"product_lines"`
}

type productLineCursor struct {
	LastUpdateTime time.Time `json:"last_update_time"`
}

type searchRequest struct {
	ChildModuleIDs []string `json:"childModuleIds"`
	Keyword        string   `json:"keyword"`
	MainModuleIDs  []string `json:"mainModuleIds"`
	ProductLineID  string   `json:"productLineId"`
	VersionID      string   `json:"versionId"`
	PageNum        int      `json:"pageNum"`
	PageSize       int      `json:"pageSize"`
}

type searchResponse struct {
	Code int `json:"code"`
	Rows struct {
		Content []struct {
			SourceID   int64  `json:"source_id"`
			Title      string `json:"title"`
			UpdateTime string `json:"update_time"`
			Status     int    `json:"product_status"`
		} `json:"content"`
		Last bool `json:"last"`
	} `json:"rows"`
}

type detailResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Rows struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Status     int    `json:"status"`
		Content    string `json:"content"`
		UpdateTime string `json:"updateTime"`
		CreateTime string `json:"createTime"`
		ProductID  int64  `json:"productId"`
	} `json:"rows"`
}

type authRequest struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type authResponse struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

func NewConnector() *Connector { return &Connector{} }

func (*Connector) Type() string { return connectorType }

func (*Connector) Validate(ctx context.Context, config *types.DataSourceConfig) error {
	cfg, err := parseConfig(config)
	if err != nil {
		return err
	}
	_, err = requestAuth(ctx, cfg, http.MethodGet, "/spt/openapi/case/es/getDetailById/59363", nil)
	return err
}

func (c *Connector) ListResources(_ context.Context, config *types.DataSourceConfig, parentID string) ([]types.Resource, error) {
	if parentID != "" {
		return []types.Resource{}, nil
	}
	cfg, err := parseConfig(config)
	if err != nil {
		return nil, err
	}
	resources := make([]types.Resource, 0, len(cfg.ProductLineIDs))
	for _, id := range cfg.ProductLineIDs {
		resources = append(resources, types.Resource{ExternalID: id, Name: "Support 产品线 " + id, Type: "product_line"})
	}
	return resources, nil
}

func (*Connector) ResolveResourceAncestors(_ context.Context, _ *types.DataSourceConfig, _ []string) ([]string, error) {
	return []string{}, nil
}

func (c *Connector) FetchAll(ctx context.Context, config *types.DataSourceConfig, _ []string) ([]types.FetchedItem, error) {
	return c.fetch(ctx, config, nil, true)
}

func (c *Connector) FetchIncremental(ctx context.Context, config *types.DataSourceConfig, old *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error) {
	items, next, err := c.fetchIncremental(ctx, config, old)
	return items, next, err
}

func (c *Connector) FetchStream(ctx context.Context, config *types.DataSourceConfig, old *types.SyncCursor, h datasource.StreamHandler) (*types.SyncCursor, error) {
	state := readCursor(old)
	err := c.fetchWithState(ctx, config, &state, false, func(item types.FetchedItem) error {
		return h.Emit(ctx, item)
	})
	if err != nil {
		return nil, err
	}
	next := newCursor(state)
	if err := h.Checkpoint(ctx, next); err != nil {
		return nil, err
	}
	return next, nil
}

func (c *Connector) fetchIncremental(ctx context.Context, config *types.DataSourceConfig, old *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error) {
	state := readCursor(old)
	var items []types.FetchedItem
	err := c.fetchWithState(ctx, config, &state, false, func(item types.FetchedItem) error {
		items = append(items, item)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return items, newCursor(state), nil
}

func readCursor(old *types.SyncCursor) cursorState {
	state := cursorState{Version: 1, ProductLines: map[string]productLineCursor{}}
	if old != nil && len(old.ConnectorCursor) > 0 {
		b, err := json.Marshal(old.ConnectorCursor)
		if err == nil {
			_ = json.Unmarshal(b, &state)
		}
	}
	if state.ProductLines == nil {
		state.ProductLines = map[string]productLineCursor{}
	}
	return state
}

func (c *Connector) fetch(ctx context.Context, config *types.DataSourceConfig, _ *types.SyncCursor, full bool) ([]types.FetchedItem, error) {
	state := cursorState{Version: 1, ProductLines: map[string]productLineCursor{}}
	var items []types.FetchedItem
	err := c.fetchWithState(ctx, config, &state, full, func(item types.FetchedItem) error {
		items = append(items, item)
		return nil
	})
	return items, err
}

func (c *Connector) fetchWithState(ctx context.Context, config *types.DataSourceConfig, state *cursorState, full bool, emit func(types.FetchedItem) error) error {
	cfg, err := parseConfig(config)
	if err != nil {
		return err
	}
	for _, productLineID := range cfg.ProductLineIDs {
		previous := state.ProductLines[productLineID]
		newest := previous.LastUpdateTime
		page := 0
		for {
			body, _ := json.Marshal(searchRequest{ChildModuleIDs: []string{}, MainModuleIDs: []string{}, ProductLineID: productLineID, PageNum: page, PageSize: cfg.PageSize})
			payload, err := requestAuth(ctx, cfg, http.MethodPost, "/spt/openapi/case/es/search", body)
			if err != nil {
				return err
			}
			var search searchResponse
			if err := json.Unmarshal(payload, &search); err != nil {
				return fmt.Errorf("support search response: %w", err)
			}
			for _, row := range search.Rows.Content {
				if row.SourceID <= 0 {
					return fmt.Errorf("support search returned invalid source_id")
				}
				updated, err := parseSupportTime(row.UpdateTime)
				if err != nil {
					return fmt.Errorf("support update_time %q: %w", row.UpdateTime, err)
				}
				if !full && !previous.LastUpdateTime.IsZero() && updated.Before(previous.LastUpdateTime) {
					page = -1
					break
				}
				item, err := c.fetchDetail(ctx, cfg, productLineID, row.SourceID)
				if err != nil {
					return err
				}
				if err := emit(item); err != nil {
					return err
				}
				if updated.After(newest) {
					newest = updated
				}
			}
			if page == -1 || search.Rows.Last {
				break
			}
			page++
		}
		state.ProductLines[productLineID] = productLineCursor{LastUpdateTime: newest}
	}
	return nil
}

func (c *Connector) fetchDetail(ctx context.Context, cfg Config, productLineID string, sourceID int64) (types.FetchedItem, error) {
	payload, err := requestAuth(ctx, cfg, http.MethodGet, "/spt/openapi/case/es/getDetailById/"+strconv.FormatInt(sourceID, 10), nil)
	if err != nil {
		return types.FetchedItem{}, err
	}
	var detail detailResponse
	if err := json.Unmarshal(payload, &detail); err != nil {
		return types.FetchedItem{}, fmt.Errorf("support detail response: %w", err)
	}
	if detail.Rows.Status != 1 {
		return types.FetchedItem{ExternalID: "support:" + strconv.FormatInt(sourceID, 10), Title: detail.Rows.Name, IsDeleted: true, Metadata: map[string]string{"support_product_line_id": productLineID}}, nil
	}
	updated, err := parseSupportTime(detail.Rows.UpdateTime)
	if err != nil {
		return types.FetchedItem{}, err
	}
	created, _ := parseSupportTime(detail.Rows.CreateTime)
	return types.FetchedItem{
		ExternalID:  "support:" + strconv.FormatInt(sourceID, 10),
		Title:       detail.Rows.Name,
		Content:     []byte(cleanHTML(detail.Rows.Content)),
		ContentType: "text/markdown",
		FileName:    strconv.FormatInt(sourceID, 10) + ".md",
		UpdatedAt:   updated,
		CreatedAt:   created,
		Metadata:    map[string]string{"support_product_line_id": productLineID, "support_url": cfg.BaseURL + "/?pageType=4&category_id=" + strconv.FormatInt(sourceID, 10)},
	}, nil
}

func parseConfig(config *types.DataSourceConfig) (Config, error) {
	if config == nil {
		return Config{}, fmt.Errorf("%w: nil config", datasource.ErrInvalidConfig)
	}
	baseURL := "https://support.sangfor.com.cn"
	if v, ok := config.Settings["base_url"].(string); ok && strings.TrimSpace(v) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if err := datasource.ValidateConnectorBaseURL(baseURL); err != nil {
		return Config{}, err
	}
	ids := []string{}
	if raw, ok := config.Settings["product_line_ids"].([]interface{}); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				ids = append(ids, strings.TrimSpace(s))
			}
		}
	}
	if len(ids) == 0 {
		if v, ok := config.Settings["product_line_id"].(string); ok && strings.TrimSpace(v) != "" {
			ids = []string{strings.TrimSpace(v)}
		}
	}
	if len(ids) == 0 {
		return Config{}, fmt.Errorf("%w: settings.product_line_ids is required", datasource.ErrInvalidConfig)
	}
	authID, _ := config.Settings["auth_session_id"].(string)
	if strings.TrimSpace(authID) == "" {
		return Config{}, fmt.Errorf("%w: settings.auth_session_id is required", datasource.ErrInvalidCredentials)
	}
	pageSize := 20
	if v, ok := config.Settings["page_size"].(float64); ok && v >= 1 && v <= 100 {
		pageSize = int(v)
	}
	return Config{BaseURL: baseURL, ProductLineIDs: ids, AuthSessionID: authID, PageSize: pageSize}, nil
}

func newCursor(state cursorState) *types.SyncCursor {
	b, _ := json.Marshal(state)
	var cursor map[string]interface{}
	_ = json.Unmarshal(b, &cursor)
	return &types.SyncCursor{ConnectorCursor: cursor}
}

func requestAuth(ctx context.Context, cfg Config, method, path string, body []byte) ([]byte, error) {
	socket := strings.TrimSpace(os.Getenv("SUPPORT_AUTH_SOCKET"))
	if socket == "" {
		return nil, fmt.Errorf("SUPPORT_AUTH_SOCKET is required")
	}
	client := &http.Client{Timeout: 45 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	reqBody, _ := json.Marshal(authRequest{Method: method, Path: path, Body: body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://support-auth/v1/sessions/"+url.PathEscape(cfg.AuthSessionID)+"/request", strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token := strings.TrimSpace(os.Getenv("SUPPORT_AUTH_SERVICE_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("support auth service: %w", err)
	}
	defer resp.Body.Close()
	var out authResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("SUPPORT_AUTH_REQUIRED")
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("support auth service HTTP %d", resp.StatusCode)
	}
	if out.Status == http.StatusUnauthorized || out.Status == http.StatusForbidden {
		return nil, fmt.Errorf("SUPPORT_AUTH_REQUIRED")
	}
	if out.Status >= 400 {
		return nil, fmt.Errorf("support API HTTP %d", out.Status)
	}
	var envelope struct {
		Code    int    `json:"code"`
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if json.Unmarshal(out.Body, &envelope) == nil {
		if envelope.Code == 666 {
			return nil, fmt.Errorf("SUPPORT_AUTH_REQUIRED")
		}
		if envelope.Code != 0 || !envelope.Success {
			return nil, fmt.Errorf("support API code %d: %s", envelope.Code, envelope.Msg)
		}
	}
	return out.Body, nil
}

func parseSupportTime(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.Time{}, err
	}
	return time.ParseInLocation("2006-01-02 15:04:05", value, location)
}

func cleanHTML(source string) string {
	doc, err := xhtml.Parse(strings.NewReader(source))
	if err != nil {
		return strings.TrimSpace(html.UnescapeString(source))
	}
	var out strings.Builder
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode {
			switch node.Data {
			case "img", "script", "style":
				return
			case "input":
				for _, attr := range node.Attr {
					if attr.Key == "value" && strings.TrimSpace(attr.Val) != "" {
						value := strings.TrimSpace(attr.Val)
						value = strings.TrimSpace(strings.TrimPrefix(value, "*"))
						out.WriteString("\n## ")
						out.WriteString(value)
						out.WriteString("\n")
					}
				}
				return
			case "pre":
				out.WriteString("\n```\n")
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					writeText(child, &out)
				}
				out.WriteString("\n```\n")
				return
			case "li":
				out.WriteString("\n- ")
			case "p", "div", "section", "br":
				out.WriteString("\n")
			}
		}
		if node.Type == xhtml.TextNode {
			out.WriteString(html.UnescapeString(node.Data))
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	lines := strings.Split(out.String(), "\n")
	cleaned := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !blank {
				cleaned = append(cleaned, "")
			}
			blank = true
			continue
		}
		cleaned = append(cleaned, line)
		blank = false
	}
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}

func writeText(node *xhtml.Node, out *strings.Builder) {
	if node.Type == xhtml.TextNode {
		out.WriteString(html.UnescapeString(node.Data))
		return
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		writeText(child, out)
	}
}
