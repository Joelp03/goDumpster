package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alexflint/go-arg"
)

// GoDumpster represents a tool to dump a Git repository from a web server.
type GoDumpster struct {
	BaseURL     string // Base URL (e.g., http://example.com/.git)
	ProjectDir  string // Output directory (e.g., example.com)
	WorkerCount int    // Number of concurrent workers
}

// Entry represents a file entry in the Git index.
type Entry struct {
	SHA1 [20]byte
	Name string
}

// GitCommit represents a commit in the repository
type GitCommit struct {
	SHA1      string
	Tree      string
	Parents   []string
	Author    GitUser
	Committer GitUser
	Message   string
	Timestamp time.Time
}

// GitUser represents author/committer information
type GitUser struct {
	Name  string
	Email string
	Date  time.Time
}

// GitObject represents a Git object with its type and content
type GitObject struct {
	Type    string // "commit", "tree", "blob", "tag"
	Size    int
	Content []byte
}

var refs = []string{
	"FETCH_HEAD",
	"HEAD",
	"ORIG_HEAD",
	"config",
	"info/refs",
	"logs/HEAD",
	"logs/refs/heads/main",
	"logs/refs/heads/master",
	"logs/refs/heads/staging",
	"logs/refs/heads/production",
	"logs/refs/heads/development",
	"logs/refs/remotes/origin/HEAD",
	"logs/refs/remotes/origin/main",
	"logs/refs/remotes/origin/master",
	"logs/refs/remotes/origin/staging",
	"logs/refs/remotes/origin/production",
	"logs/refs/remotes/origin/development",
	"logs/refs/stash",
	"packed-refs",
	"refs/heads/main",
	"refs/heads/master",
	"refs/heads/staging",
	"refs/heads/production",
	"refs/heads/development",
	"refs/remotes/origin/HEAD",
	"refs/remotes/origin/main",
	"refs/remotes/origin/master",
	"refs/remotes/origin/staging",
	"refs/remotes/origin/production",
	"refs/remotes/origin/development",
	"refs/stash",
	"refs/wip/wtree/refs/heads/main",
	"refs/wip/wtree/refs/heads/master",
	"refs/wip/wtree/refs/heads/staging",
	"refs/wip/wtree/refs/heads/production",
	"refs/wip/wtree/refs/heads/development",
	"refs/wip/index/refs/heads/main",
	"refs/wip/index/refs/heads/master",
	"refs/wip/index/refs/heads/staging",
	"refs/wip/index/refs/heads/production",
	"refs/wip/index/refs/heads/development",
}

// NewGoDumpster creates a new GoDumpster instance.
func NewGoDumpster(gitURL string, workers int, outputDir string) *GoDumpster {
	// Determine project directory
	projectDir := outputDir
	if projectDir == "" || projectDir == "." {
		domain := parseURLDomain(gitURL)
		if domain == "" {
			return nil
		}
		projectDir = domain
	}

	url := gitURL
	if !strings.Contains(url, ".git") {
		url = strings.TrimSuffix(url, "/") + "/" + ".git"
	}

	return &GoDumpster{
		BaseURL:     strings.TrimSuffix(url, "/"),
		ProjectDir:  projectDir,
		WorkerCount: workers,
	}
}

// Run starts the entire dumping process.
func (g *GoDumpster) Run() {
	fmt.Printf("[+] Starting dump from %s\n", g.BaseURL)

	// Step 1: Create project directory and .git structure
	if err := os.MkdirAll(g.ProjectDir, 0755); err != nil {
		log.Fatalf("failed to create output directory %s: %v", g.ProjectDir, err)
	}

	gitDir := filepath.Join(g.ProjectDir, ".git")
	if err := g.createGitStructure(gitDir); err != nil {
		log.Fatalf("failed to create .git structure: %v", err)
	}

	absPath, _ := filepath.Abs(g.ProjectDir)
	fmt.Printf("[+] Output directory: %s\n", absPath)

	// Step 2: Download and save index to .git/index
	indexURL := g.BaseURL + "/index"
	indexData := g.getRequest(indexURL)
	indexPath := filepath.Join(gitDir, "index")
	if err := os.WriteFile(indexPath, indexData, 0644); err != nil {
		log.Fatalf("failed to save index file: %v", err)
	}

	// Step 3: Parse index
	entries := g.parseIndex(indexPath)
	fmt.Printf("[+] Found %d entries in index\n", len(entries))

	// Step 4: Download all Git objects (commits, trees, blobs)
	fmt.Println("[+] Downloading Git objects...")
	g.downloadAllObjects(entries, gitDir)

	// Step 5: Download references and recreate repo structure
	fmt.Println("[+] Downloading references...")
	g.downloadReferences(gitDir)

	// Step 6: Extract working directory files
	fmt.Println("[+] Extracting working directory files...")
	g.extractWorkingDirectory(entries)

	fmt.Println("\n[+] Git repository reconstruction completed!")
	fmt.Printf("[+] You can now use: cd %s && git log\n", g.ProjectDir)
}

// createGitStructure creates the necessary .git directory structure
func (g *GoDumpster) createGitStructure(gitDir string) error {
	dirs := []string{
		gitDir,
		filepath.Join(gitDir, "objects"),
		filepath.Join(gitDir, "refs"),
		filepath.Join(gitDir, "refs", "heads"),
		filepath.Join(gitDir, "refs", "remotes"),
		filepath.Join(gitDir, "refs", "remotes", "origin"),
		filepath.Join(gitDir, "refs", "tags"),
		filepath.Join(gitDir, "logs"),
		filepath.Join(gitDir, "logs", "refs"),
		filepath.Join(gitDir, "logs", "refs", "heads"),
		filepath.Join(gitDir, "logs", "refs", "remotes"),
		filepath.Join(gitDir, "logs", "refs", "remotes", "origin"),
		filepath.Join(gitDir, "info"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	return nil
}

// downloadAllObjects downloads all Git objects and stores them in .git/objects
func (g *GoDumpster) downloadAllObjects(entries []Entry, gitDir string) {
	objectsDir := filepath.Join(gitDir, "objects")

	// Set to track all objects we need to download
	objectsToDownload := make(map[string]bool)

	// Add all objects from index entries
	for _, entry := range entries {
		sha1Hex := hex.EncodeToString(entry.SHA1[:])
		objectsToDownload[sha1Hex] = true
	}

	// Get HEAD and walk commit history to find all objects
	headSHA, err := g.getHEADCommit()
	if err != nil {
		fmt.Printf("[-] Could not get HEAD: %v\n", err)
	} else {
		g.walkAllObjects(headSHA, objectsToDownload)
	}

	fmt.Printf("[+] Found %d objects to download\n", len(objectsToDownload))

	// Download all objects concurrently
	queue := make(chan string, len(objectsToDownload))
	for sha1 := range objectsToDownload {
		queue <- sha1
	}
	close(queue)

	var wg sync.WaitGroup
	var mu sync.Mutex
	downloaded := 0

	for i := 0; i < g.WorkerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sha1 := range queue {
				if g.downloadObject(sha1, objectsDir) {
					mu.Lock()
					downloaded++
					if downloaded%50 == 0 {
						fmt.Printf("[+] Downloaded %d/%d objects\n", downloaded, len(objectsToDownload))
					}
					mu.Unlock()
				}
			}
		}()
	}

	wg.Wait()
	fmt.Printf("[+] Downloaded %d objects total\n", downloaded)
}

// walkAllObjects recursively finds all objects (commits, trees, blobs) starting from a commit
func (g *GoDumpster) walkAllObjects(startSHA string, objects map[string]bool) {
	visited := make(map[string]bool)
	queue := []string{startSHA}

	for len(queue) > 0 {
		sha1 := queue[0]
		queue = queue[1:]

		if visited[sha1] || len(sha1) < 4 {
			continue
		}
		visited[sha1] = true
		objects[sha1] = true

		// Get the object to determine its type and find references
		obj, err := g.getGitObjectWithType(sha1)
		if err != nil {
			continue
		}

		switch obj.Type {
		case "commit":
			// Parse commit to find tree and parents
			commit, err := g.parseCommit(sha1, obj.Content)
			if err == nil {
				// Add tree
				if commit.Tree != "" {
					queue = append(queue, commit.Tree)
				}
				// Add parents
				queue = append(queue, commit.Parents...)
			}

		case "tree":
			// Parse tree to find all blobs and subtrees
			treeObjects := g.parseTree(obj.Content)
			queue = append(queue, treeObjects...)
		}
	}
}

// parseTree extracts SHA1s from a tree object
func (g *GoDumpster) parseTree(content []byte) []string {
	var objects []string
	offset := 0

	for offset < len(content) {
		// Find null byte (end of mode + filename)
		nullIndex := bytes.IndexByte(content[offset:], 0)
		if nullIndex == -1 {
			break
		}

		// Skip to SHA1 (20 bytes after null)
		shaOffset := offset + nullIndex + 1
		if shaOffset+20 > len(content) {
			break
		}

		// Extract SHA1
		sha1 := hex.EncodeToString(content[shaOffset : shaOffset+20])
		objects = append(objects, sha1)

		// Move to next entry
		offset = shaOffset + 20
	}

	return objects
}

// downloadObject downloads a single Git object and saves it to .git/objects
func (g *GoDumpster) downloadObject(sha1 string, objectsDir string) bool {
	if len(sha1) < 2 {
		return false
	}

	// Create subdirectory
	subDir := filepath.Join(objectsDir, sha1[:2])
	if err := os.MkdirAll(subDir, 0755); err != nil {
		return false
	}

	// Download object
	url := fmt.Sprintf("%s/objects/%s/%s", g.BaseURL, sha1[:2], sha1[2:])
	resp, err := http.Get(url)
	if err != nil || resp.StatusCode != 200 {
		return false
	}
	defer resp.Body.Close()

	// Save compressed object directly (don't decompress)
	objectPath := filepath.Join(subDir, sha1[2:])
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return false
	}

	return os.WriteFile(objectPath, data, 0444) == nil
}

// downloadReferences downloads and recreates all Git references
func (g *GoDumpster) downloadReferences(gitDir string) {
	// Download main references
	mainRefs := []string{"HEAD", "refs/heads/main", "refs/heads/master"}

	for _, ref := range mainRefs {
		content, err := g.getGitRef(ref)
		if err != nil {
			continue
		}

		refPath := filepath.Join(gitDir, ref)
		refDir := filepath.Dir(refPath)
		os.MkdirAll(refDir, 0755)

		if err := os.WriteFile(refPath, []byte(content+"\n"), 0644); err == nil {
			fmt.Printf("[+] Downloaded ref: %s\n", ref)
		}
	}

	// Download packed-refs if available
	packedRefs, err := g.getGitRef("packed-refs")
	if err == nil {
		packedRefsPath := filepath.Join(gitDir, "packed-refs")
		os.WriteFile(packedRefsPath, []byte(packedRefs), 0644)
		fmt.Println("[+] Downloaded packed-refs")
	}

	// Try additional common refs
	additionalRefs := []string{
		"refs/remotes/origin/main",
		"refs/remotes/origin/master",
		"refs/heads/development",
		"refs/heads/staging",
	}

	for _, ref := range additionalRefs {
		content, err := g.getGitRef(ref)
		if err != nil {
			continue
		}

		refPath := filepath.Join(gitDir, ref)
		refDir := filepath.Dir(refPath)
		os.MkdirAll(refDir, 0755)
		os.WriteFile(refPath, []byte(content+"\n"), 0644)
	}
}

// extractWorkingDirectory extracts files to working directory
func (g *GoDumpster) extractWorkingDirectory(entries []Entry) {
	var wg sync.WaitGroup
	queue := make(chan Entry, len(entries))

	// Filter valid entries
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name != "" && !strings.Contains(name, "..") {
			queue <- Entry{SHA1: entry.SHA1, Name: name}
		}
	}
	close(queue)

	// Process entries
	for i := 0; i < g.WorkerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for entry := range queue {
				g.extractFile(entry)
			}
		}()
	}

	wg.Wait()
}

// extractFile extracts a single file to the working directory
func (g *GoDumpster) extractFile(entry Entry) {
	sha1Hex := hex.EncodeToString(entry.SHA1[:])

	// Read object from .git/objects
	objectPath := filepath.Join(g.ProjectDir, ".git", "objects", sha1Hex[:2], sha1Hex[2:])

	// Read and decompress
	data, err := os.ReadFile(objectPath)
	if err != nil {
		return
	}

	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return
	}
	defer zr.Close()

	decompressed, err := io.ReadAll(zr)
	if err != nil {
		return
	}

	// Write to working directory
	filePath := filepath.Join(g.ProjectDir, entry.Name)
	dir := filepath.Dir(filePath)
	os.MkdirAll(dir, 0755)

	if err := os.WriteFile(filePath, decompressed, 0644); err == nil {
		fmt.Printf("[+] Extracted: %s\n", entry.Name)
	}
}

// getHEADCommit retrieves the SHA of the HEAD commit
func (g *GoDumpster) getHEADCommit() (string, error) {
	// Try to get HEAD
	headData, err := g.getGitRef("HEAD")
	if err != nil {
		return "", err
	}

	headData = strings.TrimSpace(headData)

	// If HEAD is a reference (ref: refs/heads/main)
	if strings.HasPrefix(headData, "ref: ") {
		refPath := strings.TrimPrefix(headData, "ref: ")
		return g.getGitRef(refPath)
	}

	// If HEAD is a direct SHA
	return headData, nil
}

// parseCommit parses the content of a commit object
func (g *GoDumpster) parseCommit(sha1 string, content []byte) (*GitCommit, error) {
	commit := &GitCommit{
		SHA1:    sha1,
		Parents: []string{},
	}

	lines := strings.Split(string(content), "\n")
	messageStart := -1

	for i, line := range lines {
		if line == "" {
			messageStart = i + 1
			break
		}

		parts := strings.SplitN(line, " ", 2)
		if len(parts) < 2 {
			continue
		}

		key, value := parts[0], parts[1]

		switch key {
		case "tree":
			commit.Tree = value
		case "parent":
			commit.Parents = append(commit.Parents, value)
		case "author":
			user, err := parseGitUser(value)
			if err == nil {
				commit.Author = *user
				commit.Timestamp = user.Date
			}
		case "committer":
			user, err := parseGitUser(value)
			if err == nil {
				commit.Committer = *user
			}
		}
	}

	// Extract commit message
	if messageStart > 0 && messageStart < len(lines) {
		commit.Message = strings.Join(lines[messageStart:], "\n")
		commit.Message = strings.TrimSpace(commit.Message)
	}

	return commit, nil
}

// parseGitUser parses a Git user string (e.g., "John Doe <john@example.com> 1609459200 +0000")
func parseGitUser(userStr string) (*GitUser, error) {
	// Regex to parse: "Name <email> timestamp timezone"
	re := regexp.MustCompile(`^(.+) <([^>]+)> (\d+) ([\+\-]\d{4})$`)
	matches := re.FindStringSubmatch(userStr)

	if len(matches) != 5 {
		return nil, fmt.Errorf("invalid user format: %s", userStr)
	}

	name := matches[1]
	email := matches[2]
	timestamp, err := strconv.ParseInt(matches[3], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid timestamp: %s", matches[3])
	}

	return &GitUser{
		Name:  name,
		Email: email,
		Date:  time.Unix(timestamp, 0),
	}, nil
}

// getGitObjectWithType retrieves a Git object and parses its type
func (g *GoDumpster) getGitObjectWithType(sha1 string) (*GitObject, error) {
	if len(sha1) < 4 {
		return nil, fmt.Errorf("invalid SHA1 length: %d", len(sha1))
	}

	url := fmt.Sprintf("%s/objects/%s/%s", g.BaseURL, sha1[:2], sha1[2:])
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d for object %s", resp.StatusCode, sha1)
	}

	zr, err := zlib.NewReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to create zlib reader: %w", err)
	}
	defer zr.Close()

	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("failed to read object data: %w", err)
	}

	return g.parseGitObject(data)
}

// parseGitObject parses a Git object and extracts type, size, and content
func (g *GoDumpster) parseGitObject(data []byte) (*GitObject, error) {
	nullIndex := bytes.IndexByte(data, 0)
	if nullIndex == -1 {
		return nil, fmt.Errorf("no null byte found in Git object")
	}

	header := string(data[:nullIndex])
	content := data[nullIndex+1:]

	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid object header: %s", header)
	}

	objType := parts[0]
	size, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("invalid object size: %s", parts[1])
	}

	return &GitObject{
		Type:    objType,
		Size:    size,
		Content: content,
	}, nil
}

// getRequest fetches data from a URL.
func (g *GoDumpster) getRequest(url string) []byte {
	fmt.Printf("[+] Fetching %s\n", url)
	resp, err := http.Get(url)
	if err != nil {
		log.Fatalf("HTTP request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Fatalf("HTTP %d: %s", resp.StatusCode, url)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Fatalf("failed to read response body: %v", err)
	}

	return data
}

// parseIndex reads and parses a Git index file
func (g *GoDumpster) parseIndex(filePath string) []Entry {
	f, err := os.Open(filePath)
	if err != nil {
		log.Fatalf("failed to open index file: %v", err)
	}
	defer f.Close()

	header := make([]byte, 12)
	if _, err := io.ReadFull(f, header); err != nil {
		log.Fatalf("failed to read index header: %v", err)
	}

	if string(header[:4]) != "DIRC" {
		log.Fatalf("invalid index signature: %q", string(header[:4]))
	}

	version := binary.BigEndian.Uint32(header[4:8])
	if version != 2 && version != 3 {
		log.Fatalf("unsupported index version: %d", version)
	}

	entryCount := binary.BigEndian.Uint32(header[8:12])
	fmt.Printf("[+] Git index version: %d, entries: %d\n", version, entryCount)

	entries := make([]Entry, 0, entryCount)
	for i := uint32(0); i < entryCount; i++ {
		entry, err := g.readEntry(f)
		if err != nil {
			log.Fatalf("failed to read entry %d: %v", i, err)
		}
		entries = append(entries, entry)
	}

	return entries
}

// readEntry reads a single entry from a Git index file
func (g *GoDumpster) readEntry(r io.Reader) (Entry, error) {
	var entry Entry
	fixedPart := make([]byte, 62)

	if _, err := io.ReadFull(r, fixedPart); err != nil {
		return entry, err
	}

	copy(entry.SHA1[:], fixedPart[40:60])

	var nameBuf []byte
	buf := make([]byte, 1)
	for {
		if _, err := r.Read(buf); err != nil {
			return entry, err
		}
		if buf[0] == 0 {
			break
		}
		nameBuf = append(nameBuf, buf[0])
	}

	if !utf8.Valid(nameBuf) {
		return entry, fmt.Errorf("invalid UTF-8 in path: %q", nameBuf)
	}
	entry.Name = string(nameBuf)

	// Skip padding
	length := 62 + len(nameBuf) + 1
	padding := (8 - (length % 8)) % 8
	if padding > 0 {
		padBuf := make([]byte, padding)
		if _, err := io.ReadFull(r, padBuf); err != nil {
			return entry, err
		}
	}

	return entry, nil
}

// processEntries processes index entries and refs (legacy method, kept for compatibility)
func (g *GoDumpster) processEntries(entries []Entry) {
	// This method is now mostly handled by downloadAllObjects and extractWorkingDirectory
	fmt.Println("[+] Using new object-based extraction method")
}

func (g *GoDumpster) getGitRef(ref string) (string, error) {
	url := fmt.Sprintf("%s/%s", g.BaseURL, ref)
	resp, err := http.Get(url)

	if err != nil || resp.StatusCode != 200 {
		return "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

// parseURLDomain extracts and sanitizes the domain from a URL
func parseURLDomain(rawURL string) string {
	withoutSchema := strings.TrimPrefix(rawURL, "http://")
	withoutSchema = strings.TrimPrefix(withoutSchema, "https://")
	parts := strings.Split(withoutSchema, "/")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	return strings.ReplaceAll(parts[0], ":", "_")
}

var args struct {
	Url       string `arg:"-u,--url"`
	OutputDir string `arg:"-o,--output-dir" default:"."`
	Workers   int    `arg:"-w,--workers" default:"10"`
}

func main() {
	arg.MustParse(&args)
	fmt.Printf("[+] URL: %s\n", args.Url)
	fmt.Printf("[+] Output directory: %s\n", args.OutputDir)
	dumper := NewGoDumpster(args.Url, args.Workers, args.OutputDir)
	dumper.Run()
}
