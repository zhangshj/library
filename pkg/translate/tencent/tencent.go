package tencent

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/sashabaranov/go-openai"

	"github.com/zhangshj/library/pkg/translate"
)

const (
	DefaultBatchSize     = 5
	DefaultModel         = "hy-mt2-plus"
	DefaultBaseURL       = "https://tokenhub.tencentmaas.com/v1"
	DefaultSeparator     = "<SEP>"
	ModelAuto            = "auto"
	DefaultRetryAttempts = 3
	DefaultRetryDelay    = 100 * time.Millisecond
)

// langName maps ISO 639-1 codes to Chinese language names used by TokenHub.
var langName = map[string]string{
	"zh": "中文",
	"en": "英语",
	"ja": "日语",
	"ko": "韩语",
	"fr": "法语",
	"de": "德语",
	"es": "西班牙语",
	"ru": "俄语",
	"pt": "葡萄牙语",
	"it": "意大利语",
	"vi": "越南语",
	"th": "泰语",
	"ar": "阿拉伯语",
	"hi": "印地语",
	"id": "印尼语",
	"ms": "马来语",
	"tr": "土耳其语",
	"pl": "波兰语",
	"nl": "荷兰语",
	"sv": "瑞典语",
	"da": "丹麦语",
	"fi": "芬兰语",
	"el": "希腊语",
	"cs": "捷克语",
	"ro": "罗马尼亚语",
	"hu": "匈牙利语",
	"uk": "乌克兰语",
	"bg": "保加利亚语",
	"ca": "加泰罗尼亚语",
	"no": "挪威语",
	"he": "希伯来语",
	"fa": "波斯语",
}

// Config holds TokenHub specific configuration.
type Config struct {
	translate.Config
	APIKey        string
	Model         string
	Models        []string
	BaseURL       string
	Separator     string
	Domain        string
	ModelObserver func(string)
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Config:    *translate.DefaultConfig(),
		Model:     DefaultModel,
		BaseURL:   DefaultBaseURL,
		Separator: DefaultSeparator,
	}
}

// Option defines a functional option for TokenHub client configuration.
type Option func(*Config)

// WithAPIKey sets the TokenHub API key for authentication.
func WithAPIKey(apiKey string) Option {
	return func(c *Config) {
		c.APIKey = apiKey
	}
}

// WithModel sets the translation model name.
func WithModel(model string) Option {
	return func(c *Config) {
		if model != "" {
			c.Model = model
		}
	}
}

// WithModels sets the candidate models used when ModelAuto is selected.
func WithModels(models ...string) Option {
	return func(c *Config) {
		c.Models = append([]string(nil), models...)
	}
}

// WithModelObserver registers a callback invoked with the model used for each request.
func WithModelObserver(observer func(string)) Option {
	return func(c *Config) {
		c.ModelObserver = observer
	}
}

// WithBaseURL sets the TokenHub API base URL.
func WithBaseURL(baseURL string) Option {
	return func(c *Config) {
		if baseURL != "" {
			c.BaseURL = baseURL
		}
	}
}

// WithSeparator sets the separator for batch translation.
func WithSeparator(separator string) Option {
	return func(c *Config) {
		if separator != "" {
			c.Separator = separator
		}
	}
}

// WithDomain sets the professional domain for translation (e.g. "智能驾驶", "机器人", "生物医疗").
// When empty, no domain-specific instruction is added to the prompt.
func WithDomain(domain string) Option {
	return func(c *Config) {
		c.Domain = domain
	}
}

// WithTimeout sets the HTTP timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *Config) {
		translate.WithTimeout(timeout)(&c.Config)
	}
}

// WithRegion sets the target cloud region (kept for compatibility, not used by TokenHub).
func WithRegion(region string) Option {
	return func(c *Config) {
		translate.WithRegion(region)(&c.Config)
	}
}

// Translator is the TokenHub machine translation implementation.
type Translator struct {
	client        *openai.Client
	model         string
	models        []string
	separator     string
	domain        string
	modelObserver func(string)
}

// New creates a new TokenHub Translator.
// The API key MUST be provided via WithAPIKey or in Config; otherwise New returns an error.
func New(cfg *Config, opts ...Option) (*Translator, error) {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	for _, opt := range opts {
		opt(cfg)
	}

	if cfg.APIKey == "" {
		return nil, fmt.Errorf("tencent: api key is required: %w", ErrInvalidConfig)
	}

	clientConfig := openai.DefaultConfig(cfg.APIKey)
	clientConfig.BaseURL = cfg.BaseURL
	client := openai.NewClientWithConfig(clientConfig)

	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}

	separator := cfg.Separator
	if separator == "" {
		separator = DefaultSeparator
	}

	models := append([]string(nil), cfg.Models...)
	if len(models) == 0 {
		models = []string{DefaultModel}
	}

	return &Translator{client: client, model: model, models: models, separator: separator, domain: cfg.Domain, modelObserver: cfg.ModelObserver}, nil
}

// resolveLangName converts an ISO 639-1 code to the Chinese language name expected by TokenHub.
// If the code is not in the map, it returns the original code.
func resolveLangName(code string) string {
	if name, ok := langName[code]; ok {
		return name
	}
	return code
}

// Translate sends a single translation request to TokenHub using the basic translation prompt.
func (t *Translator) Translate(ctx context.Context, text string, sourceLang, targetLang string) (string, error) {
	if text == "" {
		return "", fmt.Errorf("tencent: source text is empty: %w", ErrInvalidInput)
	}

	prompt := t.singlePrompt(text, sourceLang, targetLang)
	resp, err := t.createChatCompletion(ctx, prompt)
	if err != nil {
		return "", fmt.Errorf("tencent: translate request failed: %w", err)
	}

	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("tencent: translate request returned empty response")
	}

	return parseSingleResponse(resp.Choices[0].Message.Content), nil
}

// TranslateBatch sends a batch translation request to TokenHub using the separator-based translation prompt.
// It joins texts with the configured separator, sends a single API call, and splits the result.
func (t *Translator) TranslateBatch(ctx context.Context, texts []string, sourceLang, targetLang string) ([]string, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("tencent: source texts are empty: %w", ErrInvalidInput)
	}

	for i, text := range texts {
		if text == "" {
			return nil, fmt.Errorf("tencent: source text %d is empty: %w", i, ErrInvalidInput)
		}
		if strings.Contains(text, t.separator) {
			return nil, fmt.Errorf("tencent: source text %d contains separator %q", i, t.separator)
		}
	}

	prompt := t.batchPrompt(texts, sourceLang, targetLang)
	resp, err := t.createChatCompletion(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("tencent: batch translate request failed: %w", err)
	}

	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("tencent: batch translate request returned empty response")
	}

	parts, err := t.parseBatchResponse(resp.Choices[0].Message.Content, len(texts))
	if err != nil {
		parts = make([]string, len(texts))
		for i, text := range texts {
			parts[i], err = t.Translate(ctx, text, sourceLang, targetLang)
			if err != nil {
				return nil, fmt.Errorf("tencent: batch response invalid and single translation %d failed: %w", i, err)
			}
		}
	}

	return parts, nil
}

func (t *Translator) singlePrompt(text, sourceLang, targetLang string) string {
	domainHint := ""
	if t.domain != "" {
		domainHint = fmt.Sprintf("使用%s领域的专业术语。", t.domain)
	}
	return fmt.Sprintf("你是翻译引擎。目标语言：%s。源语言：%s。%s请对输入文本做完整翻译，必须准确、忠实。注意：<source>和</source>只是输入边界标记，不是文本内容，不要翻译、复制或输出这两个标签；只翻译两个标签之间的内容。短词、短语或不完整句子只翻译其本身，不要扩写成完整句子，不要补充主语、谓语、解释或礼貌表达。不得摘要、不得删减、不得补充、不得改写；必须保留原文中的数字和标点。原文没有句末标点时，译文不得添加句号、感叹号、问号或其他句末标点；原文有标点时才保留对应标点。输出格式：只输出一个 <target>译文</target> 标签对，译文放在标签内，不要输出其他标签或解释。例如目标语言为英语时，<source>中国</source> 对应 <target>China</target>。输入：\n<source>%s</source>", resolveLangName(targetLang), sourceLang, domainHint, escapePromptText(text))
}

func escapePromptText(text string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(text))
	return escaped.String()
}

// parseXMLTaggedText extracts the first matching XML element and ignores text outside it.
func parseXMLTaggedText(content string, tags ...string) (string, bool) {
	wanted := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		wanted[tag] = struct{}{}
	}

	decoder := xml.NewDecoder(strings.NewReader(content))
	capturedTag := ""
	nestedTag := false
	var body strings.Builder

	for {
		token, err := decoder.Token()
		if err != nil {
			return "", false
		}
		switch element := token.(type) {
		case xml.StartElement:
			if capturedTag == "" {
				if _, ok := wanted[element.Name.Local]; ok {
					capturedTag = element.Name.Local
				}
			} else {
				nestedTag = true
			}
		case xml.CharData:
			if capturedTag != "" && !nestedTag {
				body.Write([]byte(element))
			}
		case xml.EndElement:
			if capturedTag != "" && element.Name.Local == capturedTag {
				if nestedTag {
					return "", false
				}
				return strings.TrimSpace(body.String()), true
			}
		}
	}
}

func parseSingleResponse(content string) string {
	trimmed := strings.TrimSpace(content)
	for _, tag := range []string{"target", "translation"} {
		if parsed, ok := parseXMLTaggedText(trimmed, tag); ok {
			return parsed
		}
	}
	if strings.HasPrefix(trimmed, "<source>") {
		const sourceEndTag = "</source>"
		if end := strings.Index(trimmed, sourceEndTag); end >= len("<source>") {
			trimmed = trimmed[len("<source>"):end] + trimmed[end+len(sourceEndTag):]
		}
	}
	trimmed = strings.TrimSuffix(trimmed, "</source>")
	trimmed = strings.TrimSuffix(trimmed, "</translation>")
	trimmed = strings.TrimSuffix(trimmed, "</target>")
	return strings.TrimSpace(trimmed)
}

func (t *Translator) batchPrompt(texts []string, sourceLang, targetLang string) string {
	lines := make([]string, len(texts))
	for i, text := range texts {
		lines[i] = fmt.Sprintf("<item index=\"%d\"><source>%s</source></item>", i+1, escapePromptText(text))
	}
	domainHint := ""
	if t.domain != "" {
		domainHint = fmt.Sprintf("使用%s领域的专业术语。", t.domain)
	}
	return fmt.Sprintf("你是翻译引擎。目标语言：%s。源语言：%s。%s请逐项翻译以下输入。每个 item 是一条独立数据，必须按 index 原顺序返回，不能合并、遗漏或改写 index。只输出合法 XML，不要解释：输入格式为 <item index=\"N\"><source>原文</source></item>；输出格式必须为 <response><item index=\"N\"><target>译文</target></item>...</response>。每项必须返回一个 item，译文放在 <target> 标签内，不能包含其他 XML 标签。例如 <item index=\"1\"><source>中国</source></item> 翻译为英语时输出 <response><item index=\"1\"><target>China</target></item></response>。输入：\n%s", resolveLangName(targetLang), sourceLang, domainHint, strings.Join(lines, "\n"))
}

type batchResponse struct {
	Items []batchResponseItem `xml:"item"`
}

type batchResponseItem struct {
	Index       int    `xml:"index,attr"`
	Target      string `xml:"target"`
	Translation string `xml:"translation"`
}

func (t *Translator) parseBatchResponse(content string, expected int) ([]string, error) {
	var response batchResponse
	xmlContent := strings.TrimSpace(content)
	start := strings.Index(xmlContent, "<response>")
	if start >= 0 {
		closeTag := "</response>"
		endOffset := strings.Index(xmlContent[start:], closeTag)
		if endOffset >= 0 {
			xmlContent = xmlContent[start : start+endOffset+len(closeTag)]
		}
	}
	if strings.HasPrefix(xmlContent, "<response>") {
		if err := xml.Unmarshal([]byte(xmlContent), &response); err == nil && len(response.Items) == expected {
			parts := make([]string, expected)
			valid := true
			for i, item := range response.Items {
				if item.Index != i+1 {
					valid = false
					break
				}
				content := item.Target
				if content == "" {
					content = item.Translation
				}
				parts[i] = parseSingleResponse(content)
			}
			if valid {
				return parts, nil
			}
		}
	}

	parts := strings.Split(content, t.separator)
	if len(parts) != expected {
		return nil, fmt.Errorf("tencent: batch translate returned %d parts, expected %d", len(parts), expected)
	}
	for i := range parts {
		parts[i] = parseSingleResponse(parts[i])
	}
	return parts, nil
}

func (t *Translator) createChatCompletion(ctx context.Context, prompt string) (openai.ChatCompletionResponse, error) {
	modelIndex := 0
	if t.model == ModelAuto && len(t.models) > 1 {
		modelIndex = rand.Intn(len(t.models))
	}
	model := t.requestModel(modelIndex)
	for attempt := 0; attempt < DefaultRetryAttempts; attempt++ {
		if t.modelObserver != nil {
			t.modelObserver(model)
		}
		resp, err := t.client.CreateChatCompletion(ctx, openai.ChatCompletionRequest{
			Model: model,
			Messages: []openai.ChatCompletionMessage{
				{Role: "user", Content: prompt},
			},
		})
		if err == nil {
			return resp, nil
		}
		if attempt == DefaultRetryAttempts-1 || !hasHTTPErrorStatus(err) {
			return openai.ChatCompletionResponse{}, err
		}
		timer := time.NewTimer(DefaultRetryDelay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return openai.ChatCompletionResponse{}, ctx.Err()
		case <-timer.C:
		}
		if t.model == ModelAuto && len(t.models) > 1 {
			model = t.requestModel((modelIndex + attempt + 1) % len(t.models))
		}
	}
	return openai.ChatCompletionResponse{}, fmt.Errorf("tencent: request retry exhausted")
}

func (t *Translator) requestModel(index int) string {
	if t.model != ModelAuto {
		return t.model
	}
	return t.models[index%len(t.models)]
}

func hasHTTPErrorStatus(err error) bool {
	var apiErr *openai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPStatusCode != http.StatusOK
	}
	var requestErr *openai.RequestError
	if errors.As(err, &requestErr) {
		return requestErr.HTTPStatusCode != http.StatusOK
	}
	return false
}

// ErrInvalidConfig indicates the client configuration is invalid.
var ErrInvalidConfig = fmt.Errorf("invalid config")

// ErrInvalidInput indicates the input parameters are invalid.
var ErrInvalidInput = fmt.Errorf("invalid input")
