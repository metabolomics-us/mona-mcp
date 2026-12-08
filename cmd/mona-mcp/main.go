package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	monaBaseURL = "https://mona.fiehnlab.ucdavis.edu"
)

type MonaClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewMonaClient() *MonaClient {
	return &MonaClient{
		baseURL: monaBaseURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

type Spectrum struct {
	ID          string                 `json:"id"`
	Compound    []Compound             `json:"compound"`
	Spectrum    string                 `json:"spectrum"`
	MetaData    []MetaData             `json:"metaData"`
	Annotations []MetaData             `json:"annotations"`
	Submitter   *Submitter             `json:"submitter,omitempty"`
	Library     *Library               `json:"library,omitempty"`
	Tags        []Tag                  `json:"tags,omitempty"`
	Score       *Score                 `json:"score,omitempty"`
	Splash      *Splash                `json:"splash,omitempty"`
}

type Compound struct {
	Inchi    string     `json:"inchi,omitempty"`
	InchiKey string     `json:"inchiKey,omitempty"`
	Names    []Name     `json:"names,omitempty"`
	ModFile  string     `json:"molFile,omitempty"`
	MetaData []MetaData `json:"metaData,omitempty"`
	Tags     []Tag      `json:"tags,omitempty"`
}

type Name struct {
	Name     string `json:"name"`
	Computed bool   `json:"computed"`
}

type MetaData struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Unit     string `json:"unit,omitempty"`
	Computed bool   `json:"computed"`
}

type Submitter struct {
	Name string `json:"name"`
}

type Library struct {
	Name string `json:"name"`
}

type Tag struct {
	Name string `json:"name"`
}

type Score struct {
	Total float64 `json:"total"`
}

type Splash struct {
	ID string `json:"id"`
}

func (c *MonaClient) SearchSpectra(ctx context.Context, query string, page, size int) ([]Spectrum, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra/search?query=%s&page=%d&size=%d", c.baseURL, url.QueryEscape(query), page, size)

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var spectra []Spectrum
	if err := json.NewDecoder(resp.Body).Decode(&spectra); err != nil {
		return nil, fmt.Errorf("decode failed: %w", err)
	}

	return spectra, nil
}

func (c *MonaClient) GetSpectrum(ctx context.Context, id string) (*Spectrum, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra/%s", c.baseURL, id)

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("spectrum %s not found", id)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var spectrum Spectrum
	if err := json.NewDecoder(resp.Body).Decode(&spectrum); err != nil {
		return nil, fmt.Errorf("decode failed: %w", err)
	}

	return &spectrum, nil
}

func (c *MonaClient) SearchCount(ctx context.Context, query string) (int64, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra/search/count?query=%s", c.baseURL, url.QueryEscape(query))

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return 0, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var count int64
	if err := json.NewDecoder(resp.Body).Decode(&count); err != nil {
		return 0, fmt.Errorf("decode failed: %w", err)
	}

	return count, nil
}

func (c *MonaClient) ListSpectra(ctx context.Context, page, size int) ([]Spectrum, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra?page=%d&size=%d", c.baseURL, page, size)

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var spectra []Spectrum
	if err := json.NewDecoder(resp.Body).Decode(&spectra); err != nil {
		return nil, fmt.Errorf("decode failed: %w", err)
	}

	return spectra, nil
}

func filterSpectrumFields(s Spectrum, includeFullSpectrum bool) map[string]interface{} {
	result := map[string]interface{}{
		"id": s.ID,
	}

	if len(s.Compound) > 0 {
		compounds := make([]map[string]interface{}, 0, len(s.Compound))
		for _, c := range s.Compound {
			compound := map[string]interface{}{
				"inchiKey": c.InchiKey,
			}
			if len(c.Names) > 0 {
				names := make([]string, 0, len(c.Names))
				for _, n := range c.Names {
					names = append(names, n.Name)
				}
				compound["names"] = names
			}
			if c.Inchi != "" {
				compound["inchi"] = c.Inchi
			}
			if !includeFullSpectrum && c.ModFile != "" {
				compound["molFile"] = "[omitted - use include_full_data=true]"
			} else if c.ModFile != "" {
				compound["molFile"] = c.ModFile
			}
			compounds = append(compounds, compound)
		}
		result["compound"] = compounds
	}

	if includeFullSpectrum && s.Spectrum != "" {
		result["spectrum"] = s.Spectrum
	} else if s.Spectrum != "" {
		lines := strings.Split(s.Spectrum, "\n")
		result["spectrum_summary"] = fmt.Sprintf("%d peaks (full data available with include_full_data=true)", len(lines))
	}

	if len(s.MetaData) > 0 {
		metadata := make([]map[string]string, 0, len(s.MetaData))
		for _, m := range s.MetaData {
			metadata = append(metadata, map[string]string{
				"name":  m.Name,
				"value": m.Value,
			})
		}
		result["metadata"] = metadata
	}

	if s.Submitter != nil {
		result["submitter"] = s.Submitter.Name
	}
	if s.Library != nil {
		result["library"] = s.Library.Name
	}

	return result
}

func main() {
	client := NewMonaClient()

	s := mcpserver.NewMCPServer(
		"mona-mcp",
		"1.0.0",
		mcpserver.WithToolCapabilities(true),
	)

	s.AddTool(mcp.NewTool("mona_search_spectra",
		mcp.WithDescription("Search MoNA spectra by compound name, InChIKey, or metadata using Spring-filter query syntax"),
		mcp.WithString("query", mcp.Required(), mcp.Description("Spring-filter query (e.g., compound.names.name:'caffeine')")),
		mcp.WithNumber("page", mcp.Description("Page number (0-indexed, default: 0)")),
		mcp.WithNumber("size", mcp.Description("Page size (default: 10, max: 100)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		query, _ := args["query"].(string)
		if query == "" {
			return mcp.NewToolResultError("query is required"), nil
		}

		page := 0
		if p, ok := args["page"].(float64); ok {
			page = int(p)
		}

		size := 10
		if s, ok := args["size"].(float64); ok {
			size = int(s)
			if size > 100 {
				size = 100
			}
		}

		includeFull := false
		if f, ok := args["include_full_data"].(bool); ok {
			includeFull = f
		}

		spectra, err := client.SearchSpectra(ctx, query, page, size)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
		}

		results := make([]map[string]interface{}, 0, len(spectra))
		for _, spec := range spectra {
			results = append(results, filterSpectrumFields(spec, includeFull))
		}

		jsonBytes, _ := json.MarshalIndent(results, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	s.AddTool(mcp.NewTool("mona_get_spectrum",
		mcp.WithDescription("Get full spectrum details by MoNA ID"),
		mcp.WithString("id", mcp.Required(), mcp.Description("MoNA spectrum ID (e.g., MoNA_0000001)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		id, _ := args["id"].(string)
		if id == "" {
			return mcp.NewToolResultError("id is required"), nil
		}

		includeFull := false
		if f, ok := args["include_full_data"].(bool); ok {
			includeFull = f
		}

		spectrum, err := client.GetSpectrum(ctx, id)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("get failed: %v", err)), nil
		}

		result := filterSpectrumFields(*spectrum, includeFull)
		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	s.AddTool(mcp.NewTool("mona_search_count",
		mcp.WithDescription("Count total results for a search query"),
		mcp.WithString("query", mcp.Required(), mcp.Description("Spring-filter query")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		query, _ := args["query"].(string)
		if query == "" {
			return mcp.NewToolResultError("query is required"), nil
		}

		count, err := client.SearchCount(ctx, query)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("count failed: %v", err)), nil
		}

		return mcp.NewToolResultText(fmt.Sprintf("Total results: %d", count)), nil
	})

	s.AddTool(mcp.NewTool("mona_list_spectra",
		mcp.WithDescription("List all spectra with pagination"),
		mcp.WithNumber("page", mcp.Description("Page number (0-indexed, default: 0)")),
		mcp.WithNumber("size", mcp.Description("Page size (default: 10, max: 100)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()

		page := 0
		if p, ok := args["page"].(float64); ok {
			page = int(p)
		}

		size := 10
		if s, ok := args["size"].(float64); ok {
			size = int(s)
			if size > 100 {
				size = 100
			}
		}

		includeFull := false
		if f, ok := args["include_full_data"].(bool); ok {
			includeFull = f
		}

		spectra, err := client.ListSpectra(ctx, page, size)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("list failed: %v", err)), nil
		}

		results := make([]map[string]interface{}, 0, len(spectra))
		for _, spec := range spectra {
			results = append(results, filterSpectrumFields(spec, includeFull))
		}

		jsonBytes, _ := json.MarshalIndent(results, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	s.AddTool(mcp.NewTool("mona_service_info",
		mcp.WithDescription("Get MoNA service status and database statistics"),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		count, err := client.SearchCount(ctx, "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("status check failed: %v", err)), nil
		}

		info := map[string]interface{}{
			"service":       "mona-mcp",
			"version":       "1.0.0",
			"base_url":      monaBaseURL,
			"total_spectra": count,
			"status":        "operational",
		}

		jsonBytes, _ := json.MarshalIndent(info, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	port := 8080
	if p := os.Getenv("PORT"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil {
			port = parsed
		}
	}

	log.Printf("mona-mcp server starting on port %d", port)
	log.Printf("base URL: %s", monaBaseURL)

	// For now, use stdio - we'll add HTTP handler later
	if err := mcpserver.ServeStdio(s); err != nil {
		log.Fatalf("server error: %v", err)
	}
}