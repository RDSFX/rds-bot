package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultMoegirlAPIBase = "https://zh.moegirl.org.cn/api.php"
	moegirlUserAgent      = "rds-bot/1.0"
	moegirlMaxBodyBytes   = 2 << 20
)

type moegirlPage struct {
	PageID  int
	Title   string
	Extract string
}

// searchMoegirl queries Moegirlpedia via MediaWiki extracts and opensearch APIs.
func searchMoegirl(ctx context.Context, client *http.Client, apiBase, query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", fmt.Errorf("需要非空 query 参数")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if strings.TrimSpace(apiBase) == "" {
		apiBase = defaultMoegirlAPIBase
	}

	page, err := fetchMoegirlExtract(ctx, client, apiBase, query)
	if err != nil {
		return "", err
	}
	var candidates []string
	if page.PageID <= 0 || page.Extract == "" {
		candidates, err = fetchMoegirlOpenSearch(ctx, client, apiBase, query)
		if err != nil {
			return "", err
		}
		if len(candidates) == 0 {
			return "萌娘百科未收录该词条: " + query, nil
		}
		page, err = fetchMoegirlExtract(ctx, client, apiBase, candidates[0])
		if err != nil {
			return "", err
		}
		if page.PageID <= 0 || page.Extract == "" {
			return fmt.Sprintf("萌娘百科找到候选词条（%s），但暂无可用正文摘要", strings.Join(candidates, "、")), nil
		}
	}

	pageURL := "https://zh.moegirl.org.cn/" + url.PathEscape(strings.ReplaceAll(page.Title, " ", "_"))
	var b strings.Builder
	fmt.Fprintf(&b, "词条: %s\n链接: %s\n内容:\n%s", page.Title, pageURL, page.Extract)
	if len(candidates) > 1 {
		fmt.Fprintf(&b, "\n\n其他候选: %s", strings.Join(candidates[1:], "、"))
	}
	return b.String(), nil
}

func fetchMoegirlExtract(ctx context.Context, client *http.Client, apiBase, title string) (moegirlPage, error) {
	params := url.Values{
		"action":      {"query"},
		"prop":        {"extracts"},
		"explaintext": {"1"},
		"redirects":   {"1"},
		"exchars":     {"1200"},
		"titles":      {title},
		"format":      {"json"},
		"utf8":        {"1"},
	}
	body, err := doMoegirlGet(ctx, client, apiBase, params)
	if err != nil {
		return moegirlPage{}, err
	}
	var resp struct {
		Error *struct {
			Code string `json:"code"`
			Info string `json:"info"`
		} `json:"error"`
		Query struct {
			Pages map[string]struct {
				PageID  int    `json:"pageid"`
				Title   string `json:"title"`
				Extract string `json:"extract"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return moegirlPage{}, fmt.Errorf("解析萌娘百科响应失败: %w", err)
	}
	if resp.Error != nil {
		return moegirlPage{}, fmt.Errorf("萌娘百科接口错误 (%s): %s", resp.Error.Code, resp.Error.Info)
	}
	for _, p := range resp.Query.Pages {
		if p.PageID > 0 {
			return moegirlPage{
				PageID:  p.PageID,
				Title:   strings.TrimSpace(p.Title),
				Extract: strings.TrimSpace(p.Extract),
			}, nil
		}
	}
	return moegirlPage{}, nil
}

func fetchMoegirlOpenSearch(ctx context.Context, client *http.Client, apiBase, query string) ([]string, error) {
	params := url.Values{
		"action":    {"opensearch"},
		"search":    {query},
		"limit":     {"5"},
		"namespace": {"0"},
		"format":    {"json"},
	}
	body, err := doMoegirlGet(ctx, client, apiBase, params)
	if err != nil {
		return nil, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析萌娘百科检索结果失败: %w", err)
	}
	if len(raw) < 2 {
		return nil, nil
	}
	var titles []string
	if err := json.Unmarshal(raw[1], &titles); err != nil {
		return nil, fmt.Errorf("解析萌娘百科词条列表失败: %w", err)
	}
	out := make([]string, 0, len(titles))
	for _, t := range titles {
		if s := strings.TrimSpace(t); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func doMoegirlGet(ctx context.Context, client *http.Client, apiBase string, params url.Values) ([]byte, error) {
	sep := "?"
	if strings.Contains(apiBase, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+sep+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", moegirlUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("萌娘百科 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, moegirlMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > moegirlMaxBodyBytes {
		return nil, fmt.Errorf("萌娘百科响应过大")
	}
	return data, nil
}
