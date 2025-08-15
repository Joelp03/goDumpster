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
	"strings"
	"sync"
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

	// Step 1: Download and save index
	indexURL := g.BaseURL + "/index"
	indexData := g.getRequest(indexURL)
	if err := os.WriteFile("index", indexData, 0644); err != nil {
		log.Fatalf("failed to save index file: %v", err)
	}

	// Step 2: Create project directory
	if err := os.MkdirAll(g.ProjectDir, 0755); err != nil {
		log.Fatalf("failed to create output directory %s: %v", g.ProjectDir, err)
	}
	absPath, _ := filepath.Abs(g.ProjectDir)
	fmt.Printf("[+] Output directory: %s\n", absPath)

	// Step 3: Parse index
	entries := g.parseIndex("index")
	fmt.Printf("[+] Found %d entries in index\n", len(entries))

	// Step 4: Process entries concurrently
	g.processEntries(entries)

	fmt.Println("[+] Dump completed successfully.")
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

// parseIndex reads and parses a Git index file (`.git/index`) from the given file path.
//
// The Git index file contains metadata about files currently staged in the repository.
// This function:
//   - Reads the file header to validate the format.
//   - Checks the version (only versions 2 and 3 are supported).
//   - Reads the specified number of entries using readEntry().
//
// Parameters:
//
//	filePath: The path to the `.git/index` file on disk.
//
// Returns:
//
//	A slice of Entry structs, each representing a file in the index.
//
// Panics:
//   - If the file cannot be opened.
//   - If the header signature is invalid (not "DIRC").
//   - If the version is not 2 or 3.
//   - If any entry fails to read.
//
// Note: This function assumes the index has no extensions (which is common).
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

// readEntry reads a single entry from a Git index file.
//
// The entry format in the Git index is:
//   - 62 bytes of fixed metadata (permissions, timestamps, SHA-1, etc.)
//   - A null-terminated variable-length filename (UTF-8)
//   - Padding bytes (0 to 7) to align the total size to a multiple of 8
//
// Parameters:
//
//	r: An io.Reader positioned at the start of an entry (e.g., a file or buffer).
//
// Returns:
//   - Entry: The parsed entry with SHA-1 and filename.
//   - error: nil if successful; otherwise, an I/O or format error.
//
// Behavior:
//   - Reads 62-byte fixed part.
//   - Extracts the 20-byte SHA-1 hash from bytes 40–59.
//   - Reads the filename byte-by-byte until a null (0x00) byte is found.
//   - Skips padding bytes to maintain 8-byte alignment.
//
// Note: This function does not handle index extensions (e.g., tree cache, resolve undo).
//
//	It only parses basic file entries.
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

	// Validate UTF-8 (Git uses UTF-8 for paths)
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

// processEntries processes a list of Git index entries in parallel.
//
// Each entry represents a file in the repository and includes its SHA-1 hash.
// This function:
//   - Filters valid entries using isValidName().
//   - Sends them to a work queue (channel).
//   - Launches multiple worker goroutines to download/fetch each Git object.
//   - Uses a WaitGroup to wait for all workers to finish.
//
// Parameters:
//
//	entries: A slice of Entry structs (usually from parseIndex).
//	domain:  The base URL (e.g., "http://example.com/.git") where objects are hosted.
//
// Behavior:
//   - 10 worker goroutines are launched (configurable via numWorkers).
//   - Each worker reads from a shared queue until it's closed.
//   - Workers fetch the Git object (blob, tree, commit) using getGitObject().
//   - Output is synchronized with a mutex to avoid garbled prints.
//
// Note:
//   - The queue is buffered and pre-filled with all valid entries.
//   - After filling, the queue is closed to signal workers to stop when empty.
//   - This implements a "worker pool" pattern for concurrent I/O operations.
//
// Side effects:
//   - Prints progress and content of each object.
//   - Calls getGitObject (assumed to be defined elsewhere).
func (g *GoDumpster) processEntries(entries []Entry) {
	queue := make(chan Entry, len(entries))
	var wg sync.WaitGroup
	var mu sync.Mutex

	// Filter and enqueue valid entries
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name != "" && !strings.Contains(name, "..") {
			queue <- Entry{SHA1: entry.SHA1, Name: name}
		}
	}
	close(queue)

	// Launch workers
	for i := 0; i < g.WorkerCount; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for entry := range queue {
				g.processEntry(entry)
				mu.Lock()
				fmt.Printf("[Worker %d] Writing %s\n", workerID, entry.Name)
				mu.Unlock()
			}
		}(i)
	}

	wg.Wait()
}

func (g *GoDumpster) processEntry(entry Entry) {
	sha1Hex := hex.EncodeToString(entry.SHA1[:])
	content := g.getGitObject(sha1Hex)

	if content != nil {
		if err := g.writeContent(entry.Name, content); err != nil {
			fmt.Printf("[-] Failed to write %s: %v\n", entry.Name, err)
		}
	}
}

// getGitObject downloads and decompresses a Git object by SHA1.
func (g *GoDumpster) getGitObject(sha1 string) []byte {
	if len(sha1) < 4 {
		return nil
	}

	url := fmt.Sprintf("%s/objects/%s/%s", g.BaseURL, sha1[:2], sha1[2:])
	resp, err := http.Get(url)
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			fmt.Printf("[-] %s → %d\n", url, resp.StatusCode)
		}
		return nil
	}
	defer resp.Body.Close()

	zr, err := zlib.NewReader(resp.Body)
	if err != nil {
		fmt.Printf("[-] Failed to decompress %s: %v\n", sha1, err)
		return nil
	}
	defer zr.Close()

	data, err := io.ReadAll(zr)
	if err != nil {
		fmt.Printf("[-] Failed to read object %s: %v\n", sha1, err)
		return nil
	}

	return g.cleanGitObject(data)
}

// cleanGitObject removes the Git header (e.g., "blob 123\000...").
func (g *GoDumpster) cleanGitObject(data []byte) []byte {
	nullIndex := bytes.IndexByte(data, 0)
	if nullIndex == -1 {
		fmt.Println("⚠️  No null byte found in Git object (corrupted?)")
		return data
	}
	return data[nullIndex+1:]
}

// writeContent writes a file to disk under the project directory.
func (g *GoDumpster) writeContent(filePath string, content []byte) error {
	fullPath := filepath.Join(g.ProjectDir, filePath)
	dir := filepath.Dir(fullPath)

	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	return os.WriteFile(fullPath, content, 0644)
}

// parseURLDomain extracts and sanitizes the domain from a URL.
func parseURLDomain(rawURL string) string {
	// Remove schema and path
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
	OutputDir string `arg:"-o, --output-dir" default:"."`
	workers   int    `default:"10"`
}

func main() {
	arg.MustParse(&args)
	fmt.Printf("[+] URL: %s\n", args.Url)
	fmt.Printf("[+] Output directory: %s\n", args.OutputDir)
	dumper := NewGoDumpster(args.Url, 10, args.OutputDir) // 10 workers
	dumper.Run()
}
