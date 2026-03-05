// Dead Link Checker - CLI + GUI in one file
//
// Usage:
//   go run dead_link_checker.go              # Launch GUI
//   go run dead_link_checker.go [options]    # Run CLI mode
//
// CLI Examples:
//   go run dead_link_checker.go /path/to/markdown
//   go run dead_link_checker.go --web /path/to/markdown
//   go run dead_link_checker.go --file /path/to/markdown
//   go run dead_link_checker.go --interval 5s /path/to/markdown

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rivo/tview"
)

// LinkResult represents the result of checking a single link
type LinkResult struct {
	File       string `json:"file"`
	Line       int    `json:"line"`
	URL        string `json:"url"`
	LinkType   string `json:"link_type"` // local, web, anchor, special
	Status     string `json:"status"`    // ok, broken, error, skipped
	StatusCode int    `json:"status_code,omitempty"`
	Error      string `json:"error,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

// CheckConfig holds configuration for link checking
type CheckConfig struct {
	Timeout        int     `json:"timeout"`
	RateLimit      float64 `json:"rate_limit"`
	UserAgent      string  `json:"user_agent"`
	IgnorePatterns []string `json:"ignore_patterns"`
	CacheTTL       int     `json:"cache_ttl"` // seconds
}

// DefaultConfig returns default configuration
func DefaultConfig() *CheckConfig {
	return &CheckConfig{
		Timeout:   10,
		RateLimit: 0.1,
		UserAgent: "DeadLinkChecker/1.0",
		CacheTTL:  86400, // 24 hours
	}
}

// LinkCache caches web link check results
type LinkCache struct {
	mu       sync.RWMutex
	cache    map[string]CacheEntry
	cacheDir string
}

// CacheEntry represents a cached result
type CacheEntry struct {
	StatusCode int    `json:"status_code"`
	Error      string `json:"error"`
	Timestamp  int64  `json:"timestamp"`
}

// NewLinkCache creates a new link cache
func NewLinkCache() *LinkCache {
	cacheDir := ".dead_link_cache.json"
	c := &LinkCache{
		cache:    make(map[string]CacheEntry),
		cacheDir: cacheDir,
	}
	c.load()
	return c
}

func (c *LinkCache) load() {
	data, err := os.ReadFile(c.cacheDir)
	if err != nil {
		return
	}
	var cache map[string]CacheEntry
	if err := json.Unmarshal(data, &cache); err != nil {
		return
	}
	c.cache = cache
}

func (c *LinkCache) save() {
	c.mu.RLock()
	defer c.mu.RUnlock()
	data, _ := json.MarshalIndent(c.cache, "", "  ")
	os.WriteFile(c.cacheDir, data, 0644)
}

func (c *LinkCache) Get(url string) (*CacheEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if entry, ok := c.cache[url]; ok {
		if time.Now().Unix()-entry.Timestamp < int64(c.cacheTTL()) {
			return &entry, true
		}
	}
	return nil, false
}

func (c *LinkCache) cacheTTL() int {
	return 86400 // 24 hours
}

func (c *LinkCache) Set(url string, statusCode int, errStr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache[url] = CacheEntry{
		StatusCode: statusCode,
		Error:      errStr,
		Timestamp:  time.Now().Unix(),
	}
	c.save()
}

// MarkdownLinkParser extracts links from markdown files
type MarkdownLinkParser struct {
	linkPattern      *regexp.Regexp
	imagePattern     *regexp.Regexp
	wikiLinkPattern  *regexp.Regexp
	htmlLinkPattern  *regexp.Regexp
	refDefPattern    *regexp.Regexp
}

// LinkInfo represents a parsed link
type LinkInfo struct {
	Line  int
	Text  string
	URL   string
}

func NewMarkdownLinkParser() *MarkdownLinkParser {
	return &MarkdownLinkParser{
		linkPattern:     regexp.MustCompile(`\[([^\]]*)\]\(([^)]+)\)`),
		imagePattern:    regexp.MustCompile(`!\[([^\]]*)\]\(([^)]+)\)`),
		wikiLinkPattern: regexp.MustCompile(`\[\[([^\]]+)\]\]`),
		htmlLinkPattern: regexp.MustCompile(`<a\s+[^>]*href=["']([^"']+)["'][^>]*>`),
		refDefPattern:   regexp.MustCompile(`^\[([^\]]+)\]:\s*(\S+)`),
	}
}

func (p *MarkdownLinkParser) ParseFile(filePath string) ([]LinkInfo, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var links []LinkInfo
	refDefs := make(map[string]string)
	var lines []string

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}

	// Collect reference definitions
	for _, line := range lines {
		if matches := p.refDefPattern.FindStringSubmatch(line); matches != nil {
			refID := strings.ToLower(matches[1])
			url := strings.Fields(matches[2])[0]
			refDefs[refID] = url
		}
	}

	// Extract links
	for lineNum, line := range lines {
		// Standard markdown links
		for _, m := range p.linkPattern.FindAllStringSubmatch(line, -1) {
			links = append(links, LinkInfo{Line: lineNum + 1, Text: m[1], URL: strings.TrimSpace(m[2])})
		}

		// Image links
		for _, m := range p.imagePattern.FindAllStringSubmatch(line, -1) {
			links = append(links, LinkInfo{Line: lineNum + 1, Text: "img:" + m[1], URL: strings.TrimSpace(m[2])})
		}

		// Wiki-style links
		for _, m := range p.wikiLinkPattern.FindAllStringSubmatch(line, -1) {
			links = append(links, LinkInfo{Line: lineNum + 1, Text: "wiki:" + m[1], URL: m[1]})
		}

		// HTML links
		for _, m := range p.htmlLinkPattern.FindAllStringSubmatch(line, -1) {
			links = append(links, LinkInfo{Line: lineNum + 1, Text: "html_link", URL: strings.TrimSpace(m[1])})
		}

		// Reference links [text][ref]
		refPattern := regexp.MustCompile(`\[([^\]]+)\]\[([^\]]*)\]`)
		for _, m := range refPattern.FindAllStringSubmatch(line, -1) {
			refID := m[2]
			if refID == "" {
				refID = m[1]
			}
			refID = strings.ToLower(refID)
			if url, ok := refDefs[refID]; ok {
				links = append(links, LinkInfo{Line: lineNum + 1, Text: m[1], URL: url})
			}
		}
	}

	return links, scanner.Err()
}

// DeadLinkChecker is the main checker
type DeadLinkChecker struct {
	config  *CheckConfig
	cache   *LinkCache
	parser  *MarkdownLinkParser
	results []LinkResult
	mu      sync.Mutex
}

func NewDeadLinkChecker(config *CheckConfig) *DeadLinkChecker {
	return &DeadLinkChecker{
		config: config,
		cache:  NewLinkCache(),
		parser: NewMarkdownLinkParser(),
	}
}

func (c *DeadLinkChecker) categorizeLink(url string) string {
	if strings.HasPrefix(url, "#") {
		return "anchor"
	}
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return "web"
	}
	if strings.HasPrefix(url, "mailto:") || strings.HasPrefix(url, "ftp://") || strings.HasPrefix(url, "tel:") {
		return "special"
	}
	return "local"
}

func (c *DeadLinkChecker) resolveLocalLink(filePath, link string) (bool, string) {
	// Remove anchor
	link = strings.Split(link, "#")[0]

	// Skip external URLs
	if strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") ||
		strings.HasPrefix(link, "mailto:") || strings.HasPrefix(link, "ftp://") {
		return true, link
	}

	// Skip anchor-only links
	if strings.HasPrefix(link, "#") {
		return true, link
	}

	// Resolve relative path
	var resolved string
	if !filepath.IsAbs(link) {
		resolved = filepath.Join(filepath.Dir(filePath), link)
	} else {
		resolved = filepath.Join("/", strings.TrimPrefix(link, "/"))
	}

	// Check if exists
	if _, err := os.Stat(resolved); err == nil {
		return true, resolved
	}

	// Try with common extensions
	if filepath.Ext(resolved) == "" {
		for _, ext := range []string{"", ".md", ".markdown", ".txt"} {
			if _, err := os.Stat(resolved + ext); err == nil {
				return true, resolved + ext
			}
		}
	}

	return false, resolved
}

func (c *DeadLinkChecker) checkWebLink(ctx context.Context, url string) (int, string) {
	// Check cache
	if entry, ok := c.cache.Get(url); ok {
		return entry.StatusCode, entry.Error
	}

	// Check ignore patterns
	for _, pattern := range c.config.IgnorePatterns {
		if matched, _ := regexp.MatchString(pattern, url); matched {
			return 0, "ignored"
		}
	}

	// Create HTTP client
	client := &http.Client{
		Timeout: time.Duration(c.config.Timeout) * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("User-Agent", c.config.UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return 0, "timeout"
		}
		return 0, err.Error()
	}
	defer resp.Body.Close()

	// Consume body to allow connection reuse
	io.Copy(io.Discard, resp.Body)

	statusCode := resp.StatusCode
	errorStr := ""

	if statusCode >= 400 {
		errorStr = fmt.Sprintf("HTTP %d", statusCode)
	}

	c.cache.Set(url, statusCode, errorStr)
	return statusCode, errorStr
}

func (c *DeadLinkChecker) checkLocalLink(filePath, url string) (bool, string) {
	exists, resolved := c.resolveLocalLink(filePath, url)
	if exists {
		return true, "ok"
	}
	return false, fmt.Sprintf("not_found: %s", resolved)
}

func (c *DeadLinkChecker) CheckFile(ctx context.Context, filePath string, checkWeb, checkLocal bool) ([]LinkResult, error) {
	links, err := c.parser.ParseFile(filePath)
	if err != nil {
		return nil, err
	}

	var results []LinkResult

	for _, link := range links {
		linkType := c.categorizeLink(link.URL)

		// Skip if not requested type
		if linkType == "web" && !checkWeb {
			continue
		}
		if linkType == "local" && !checkLocal {
			continue
		}

		result := LinkResult{
			File:     filePath,
			Line:     link.Line,
			URL:      link.URL,
			LinkType: linkType,
			Status:   "ok",
		}

		switch linkType {
		case "web":
			statusCode, errStr := c.checkWebLink(ctx, link.URL)
			result.StatusCode = statusCode
			if errStr != "" && errStr != "ok" {
				if statusCode >= 400 {
					result.Status = "broken"
				} else {
					result.Status = "error"
				}
				result.Error = errStr
			}
			if errStr == "ignored" {
				result.Status = "skipped"
				result.Notes = "Ignored by pattern"
			}

		case "local":
			exists, errStr := c.checkLocalLink(filePath, link.URL)
			if !exists {
				result.Status = "broken"
				result.Error = errStr
			}

		case "anchor":
			result.Notes = "Anchor link (not verified)"

		case "special":
			result.Notes = fmt.Sprintf("Special link type: %s", linkType)
		}

		results = append(results, result)
	}

	return results, nil
}

type ProgressCallback func(checked, total int, currentFile string)

func (c *DeadLinkChecker) CheckDirectory(ctx context.Context, path string, checkWeb, checkLocal bool, progressCb ProgressCallback) ([]LinkResult, error) {
	var mdFiles []string

	err := filepath.Walk(path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}
		if !info.IsDir() && (strings.HasSuffix(strings.ToLower(path), ".md") || strings.HasSuffix(strings.ToLower(path), ".markdown")) {
			mdFiles = append(mdFiles, path)
		}
		return nil
	})

	if err != nil {
		return nil, err
	}

	total := len(mdFiles)
	var allResults []LinkResult

	for i, file := range mdFiles {
		select {
		case <-ctx.Done():
			return c.results, ctx.Err()
		default:
		}

		results, err := c.CheckFile(ctx, file, checkWeb, checkLocal)
		if err != nil {
			continue
		}
		allResults = append(allResults, results...)

		if progressCb != nil {
			progressCb(i+1, total, filepath.Base(file))
		}

		// Rate limiting
		if checkWeb && c.config.RateLimit > 0 {
			time.Sleep(time.Duration(c.config.RateLimit * 1000) * time.Millisecond)
		}
	}

	c.mu.Lock()
	c.results = allResults
	c.mu.Unlock()

	return allResults, nil
}

func (c *DeadLinkChecker) GetBrokenLinks() []LinkResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	var broken []LinkResult
	for _, r := range c.results {
		if r.Status == "broken" {
			broken = append(broken, r)
		}
	}
	return broken
}

func (c *DeadLinkChecker) GetSummary() map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	byType := make(map[string]int)
	byStatus := make(map[string]int)
	brokenCount := 0

	for _, r := range c.results {
		byType[r.LinkType]++
		byStatus[r.Status]++
		if r.Status == "broken" {
			brokenCount++
		}
	}

	return map[string]interface{}{
		"total_links":   len(c.results),
		"by_type":       byType,
		"by_status":     byStatus,
		"broken_count":  brokenCount,
	}
}

// CLI Functions

func formatTable(results []LinkResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%-40s %-6s %-8s %-10s %s\n", "File", "Line", "Type", "Status", "URL"))
	sb.WriteString(strings.Repeat("-", 100) + "\n")

	for _, r := range results {
		sb.WriteString(fmt.Sprintf("%-40s %-6d %-8s %-10s %s\n",
			truncateString(r.File, 40), r.Line, r.LinkType, r.Status, r.URL))
	}

	return sb.String()
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func printResults(checker *DeadLinkChecker) {
	summary := checker.GetSummary()
	broken := checker.GetBrokenLinks()

	fmt.Println("\n" + strings.Repeat("=", 60))
	fmt.Println("SUMMARY")
	fmt.Println(strings.Repeat("=", 60))
	fmt.Printf("Total links: %d\n", summary["total_links"].(int))
	fmt.Printf("By type: %v\n", summary["by_type"])
	fmt.Printf("By status: %v\n", summary["by_status"])

	if len(broken) > 0 {
		fmt.Printf("\n⚠️  BROKEN LINKS (%d):\n", len(broken))
		fmt.Println(strings.Repeat("-", 60))
		fmt.Println(formatTable(broken))
	} else {
		fmt.Println("\n✅ No broken links found!")
	}
}

func runCLI(args []string) {
	fs := flag.NewFlagSet("dead_link_checker", flag.ExitOnError)

	web := fs.Bool("web", true, "Check web URLs")
	noWeb := fs.Bool("no-web", false, "Skip web URL checking")
	local := fs.Bool("file", true, "Check local file links")
	noLocal := fs.Bool("no-file", false, "Skip local file link checking")
	timeout := fs.Int("timeout", 10, "HTTP timeout in seconds")
	rateLimit := fs.Float64("rate-limit", 0.1, "Rate limit between requests in seconds")
	interval := fs.String("interval", "", "Watch mode: refresh interval (e.g., '5s')")

	ignorePattern := fs.String("ignore", "", "Regex patterns to ignore (comma-separated)")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: dead_link_checker [options] <path>\n\n")
		fmt.Fprintf(os.Stderr, "Options:\n")
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  dead_link_checker /path/to/markdown\n")
		fmt.Fprintf(os.Stderr, "  dead_link_checker --web /path/to/markdown\n")
		fmt.Fprintf(os.Stderr, "  dead_link_checker --interval 5s /path\n")
	}

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	if fs.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "Error: path required\n")
		fs.Usage()
		os.Exit(1)
	}

	path := fs.Arg(0)

	// Handle negation flags
	if *noWeb {
		*web = false
	}
	if *noLocal {
		*local = false
	}

	// Parse ignore patterns
	var ignorePatterns []string
	if *ignorePattern != "" {
		ignorePatterns = strings.Split(*ignorePattern, ",")
	}

	config := &CheckConfig{
		Timeout:        *timeout,
		RateLimit:      *rateLimit,
		UserAgent:      "DeadLinkChecker/1.0",
		IgnorePatterns: ignorePatterns,
	}

	checker := NewDeadLinkChecker(config)

	fmt.Printf("Scanning: %s\n", path)
	fmt.Printf("Mode: web=%v, local=%v\n\n", *web, *local)

	ctx := context.Background()

	if *interval != "" {
		// Watch mode
		intervalSec := 5
		if strings.HasSuffix(*interval, "s") {
			fmt.Sscanf(*interval, "%ds", &intervalSec)
		} else {
			fmt.Sscanf(*interval, "%d", &intervalSec)
		}

		for {
			// Clear screen
			if runtime.GOOS == "windows" {
				os.Stdout.Write([]byte("\033[H\033[2J"))
			} else {
				os.Stdout.Write([]byte("\033[H\033[2J"))
			}

			fmt.Printf("Dead Link Checker - Watch Mode (refresh: %ds)\n", intervalSec)
			fmt.Println(strings.Repeat("=", 60))

			_, err := checker.CheckDirectory(ctx, path, *web, *local, nil)
			if err != nil && err != context.Canceled {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}

			printResults(checker)
			fmt.Printf("\nNext refresh in %d seconds... (Ctrl+C to stop)\n", intervalSec)
			time.Sleep(time.Duration(intervalSec) * time.Second)
		}
	} else {
		_, err := checker.CheckDirectory(ctx, path, *web, *local, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		printResults(checker)
	}
}

// GUI Functions

func runGUI() {
	app := tview.NewApplication()

	// Create main frame
	frame := tview.NewFrame(nil)
	frame.SetBorders(0, 0, 0, 0, 0, 0)

	// Path input
	pathLabel := tview.NewTextView().SetText("Directory:")
	pathInput := tview.NewInputField().SetFieldWidth(60)

	browseBtn := tview.NewButton("Browse...")
	browseBtn.SetSelectedFunc(func() {
		// Simple directory selection - in production would use file dialog
		current := pathInput.GetText()
		if current == "" {
			current = "."
		}
		pathInput.SetText(current)
	})

	pathFlex := tview.NewFlex().
		AddItem(pathLabel, 10, 0, false).
		AddItem(pathInput, 0, 1, true).
		AddItem(browseBtn, 10, 0, false)

	// Checkboxes
	checkWeb := true
	checkLocal := true

	webCheck := tview.NewCheckbox().SetChecked(true).SetLabel("Check Web URLs")
	webCheck.SetChangedFunc(func(checked bool) { checkWeb = checked })

	localCheck := tview.NewCheckbox().SetChecked(true).SetLabel("Check Local Links")
	localCheck.SetChangedFunc(func(checked bool) { checkLocal = checked })

	optionsFlex := tview.NewFlex().
		AddItem(webCheck, 20, 0, false).
		AddItem(localCheck, 20, 0, false)

	// Progress text
	progressText := tview.NewTextView().SetText("Progress: 0%").SetDynamicColors(true)

	statusText := tview.NewTextView().SetText("Ready").SetDynamicColors(true)

	// Results text view
	resultsView := tview.NewTextView().SetDynamicColors(true)
	resultsView.SetBorder(true).SetTitle("Results")
	resultsView.SetScrollable(true)

	// Control buttons
	var checker *DeadLinkChecker
	var cancel context.CancelFunc

	startBtn := tview.NewButton("Start")
	stopBtn := tview.NewButton("Stop")
	clearBtn := tview.NewButton("Clear")
	exportBtn := tview.NewButton("Export")

	stopBtn.SetDisabled(true)

	startBtn.SetSelectedFunc(func() {
		path := pathInput.GetText()
		if path == "" {
			resultsView.SetText("[red]Please enter a directory path[/]")
			return
		}

		if _, err := os.Stat(path); os.IsNotExist(err) {
			resultsView.SetText("[red]Directory does not exist: " + path + "[/]")
			return
		}

		startBtn.SetDisabled(true)
		stopBtn.SetDisabled(false)

		config := DefaultConfig()
		checker = NewDeadLinkChecker(config)

		ctx, cancelFunc := context.WithCancel(context.Background())
		cancel = cancelFunc

		go func() {
			totalFiles := 0
			filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
				if !info.IsDir() && (strings.HasSuffix(strings.ToLower(p), ".md") || strings.HasSuffix(strings.ToLower(p), ".markdown")) {
					totalFiles++
				}
				return nil
			})

			progressCb := func(c, t int, file string) {
				app.QueueUpdateDraw(func() {
					progressText.SetText(fmt.Sprintf("Progress: [green]%d%%[white] (%d/%d) - %s", int(float64(c)/float64(t)*100), c, t, file))
					statusText.SetText(fmt.Sprintf("Checking: %s", file))
				})
			}

			_, err := checker.CheckDirectory(ctx, path, checkWeb, checkLocal, progressCb)

			app.QueueUpdateDraw(func() {
				startBtn.SetDisabled(false)
				stopBtn.SetDisabled(true)
				statusText.SetText("Ready")
				progressText.SetText("Progress: 100%")

				if err != nil && err != context.Canceled {
					resultsView.SetText("[red]Error: " + err.Error() + "[/]")
					return
				}

				displayResults(checker, resultsView)
			})
		}()
	})

	stopBtn.SetSelectedFunc(func() {
		if cancel != nil {
			cancel()
		}
		startBtn.SetDisabled(false)
		stopBtn.SetDisabled(true)
		statusText.SetText("Stopped by user")
	})

	clearBtn.SetSelectedFunc(func() {
		resultsView.Clear()
		progressText.SetText("Progress: 0%")
		statusText.SetText("Ready")
	})

	exportBtn.SetSelectedFunc(func() {
		if checker == nil {
			resultsView.SetText("[yellow]No results to export[/]")
			return
		}

		exportPath := "dead_link_report.json"
		data, _ := json.MarshalIndent(checker.results, "", "  ")
		if err := os.WriteFile(exportPath, data, 0644); err != nil {
			resultsView.SetText("[red]Export failed: " + err.Error() + "[/]")
		} else {
			resultsView.SetText("[green]Results exported to: " + exportPath + "[/]")
		}
	})

	buttonFlex := tview.NewFlex().
		AddItem(startBtn, 10, 0, false).
		AddItem(stopBtn, 10, 0, false).
		AddItem(clearBtn, 10, 0, false).
		AddItem(exportBtn, 10, 0, false)

	// Layout
	contentFlex := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(tview.NewTextView().SetText("Dead Link Checker").SetTextAlign(tview.AlignCenter), 1, 0, false).
		AddItem(tview.NewBox(), 1, 0, false).
		AddItem(pathFlex, 1, 0, false).
		AddItem(tview.NewBox(), 1, 0, false).
		AddItem(optionsFlex, 1, 0, false).
		AddItem(tview.NewBox(), 1, 0, false).
		AddItem(buttonFlex, 1, 0, false).
		AddItem(tview.NewBox(), 1, 0, false).
		AddItem(progressText, 1, 0, false).
		AddItem(statusText, 1, 0, false).
		AddItem(resultsView, 0, 1, false)

	frame.SetPrimitive(contentFlex)

	app.SetRoot(frame, true)

	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "GUI Error: %v\n", err)
		os.Exit(1)
	}
}

func displayResults(checker *DeadLinkChecker, view *tview.TextView) {
	summary := checker.GetSummary()
	broken := checker.GetBrokenLinks()

	var sb strings.Builder

	sb.WriteString("[::b]SUMMARY[::]\n")
	sb.WriteString(strings.Repeat("=", 60) + "\n")
	sb.WriteString(fmt.Sprintf("Total links: %d\n", summary["total_links"].(int)))
	sb.WriteString(fmt.Sprintf("By type: %v\n", summary["by_type"]))
	sb.WriteString(fmt.Sprintf("By status: %v\n\n", summary["by_status"]))

	if len(broken) > 0 {
		sb.WriteString(fmt.Sprintf("[red]BROKEN LINKS (%d):[::]\n", len(broken)))
		sb.WriteString(strings.Repeat("-", 60) + "\n")
		sb.WriteString(fmt.Sprintf("%-40s %-6s %-8s %-10s %s\n", "File", "Line", "Type", "Status", "URL"))
		sb.WriteString(strings.Repeat("-", 100) + "\n")

		for _, r := range broken {
			sb.WriteString(fmt.Sprintf("[red]%-40s %-6d %-8s %-10s %s[::]\n",
				truncateString(r.File, 40), r.Line, r.LinkType, r.Status, r.URL))
		}
	} else {
		sb.WriteString("[green]✅ No broken links found![::]\n")
	}

	view.SetText(sb.String())
}

// Main entry point

func main() {
	// If no arguments (or just program name), run GUI
	if len(os.Args) <= 1 {
		runGUI()
		return
	}

	// Check if first arg is a help flag
	if os.Args[1] == "-h" || os.Args[1] == "--help" {
		runCLI(os.Args[1:])
		return
	}

	// Otherwise, run CLI
	runCLI(os.Args[1:])
}
