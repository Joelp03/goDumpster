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
)

type Entry struct {
	SHA1 [20]byte
	Name string
}

func main() {

	domain := "http://localhost:3000/.git"

	parseDomain := parseURLDomain(domain)

	data := getRequest(domain + "/index")

	if _, err := os.Stat("index"); os.IsNotExist(err) {
		os.WriteFile("index", data, 0755)
	}

	// folder of project
	if _, err := os.Stat(parseDomain); os.IsNotExist(err) {
		fmt.Println("creating dir" + parseDomain)
		os.Mkdir(parseDomain, 0755)
	}

	abs_path, _ := filepath.Abs(parseDomain)
	fmt.Println("abs_path: " + abs_path)
	entries := parseIndex("index")

	processEntries(entries, domain, parseDomain)

}

func parseURLDomain(domain string) string {
	domainParts := strings.Split(domain, "/")
	if len(domainParts) < 3 {
		return "output"
	}
	return strings.Replace(domainParts[2], ":", "_", 1)
}

func getRequest(url string) []byte {

	resp, err := http.Get(url)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)

	if err != nil {
		log.Fatal(err)
	}
	return body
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
func parseIndex(filePath string) []Entry {

	f, err := os.Open(filePath)
	if err != nil {
		log.Fatalln(err)
	}
	defer f.Close()

	header := make([]byte, 12)
	if _, err := io.ReadFull(f, header); err != nil {
		log.Fatal("Error reading header:", err)
	}

	if string(header[0:4]) != "DIRC" {
		log.Fatalf("Invalid signature: %s", string(header[0:4]))
	}

	version := binary.BigEndian.Uint32(header[4:8])
	if version != 2 && version != 3 {
		log.Fatalf("unsupported version: %d", version)
	}

	entryCount := binary.BigEndian.Uint32(header[8:12])
	fmt.Printf("Version: %d, Entries: %d\n", version, entryCount)

	entries := make([]Entry, 0, entryCount)

	for range entryCount {
		entry, err := readEntry(f)
		if err != nil {
			log.Fatalf("Error reading entry: %v", err)
		}
		entries = append(entries, entry)
	}

	return entries
}

func isValidName(name string) bool {
	return name != "" && !strings.Contains(name, "..")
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
func readEntry(r io.Reader) (Entry, error) {
	var entry Entry
	fixedPart := make([]byte, 62)

	if _, err := io.ReadFull(r, fixedPart); err != nil {
		return entry, err
	}

	// Extract SHA-1 hash from bytes 40 to 59 (20 bytes)
	copy(entry.SHA1[:], string(fixedPart[40:60]))

	// Read the filename byte-by-byte until null terminator
	nameBuf := make([]byte, 0, 256)
	buf := make([]byte, 1)

	for {
		if _, err := r.Read(buf); err != nil {
			return entry, err
		}
		if buf[0] == 0 {
			break // null terminator found
		}
		nameBuf = append(nameBuf, buf[0])
	}
	entry.Name = string(nameBuf)

	// Calculate padding to align to 8-byte boundary
	length := 62 + len(nameBuf) + 1 // 62 fixed + name + null
	padding := (8 - (length % 8)) % 8

	// Skip padding bytes
	if padding > 0 {
		padBuf := make([]byte, padding)
		if _, err := io.ReadFull(r, padBuf); err != nil {
			return entry, err
		}
	}

	fmt.Printf("entry read %+v\n", entry)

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
func processEntries(entries []Entry, domain string, parseDomain string) {
	queue := make(chan Entry, len(entries))
	var wg sync.WaitGroup
	var lock sync.Mutex
	numWorkers := 10

	for _, entry := range entries {
		entryName := strings.TrimSpace(entry.Name)
		if isValidName(entryName) {
			queue <- Entry{SHA1: entry.SHA1, Name: entryName}
		}
	}

	close(queue)

	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			for entry := range queue {
				sha1Hex := hex.EncodeToString(entry.SHA1[:])
				content := getGitObject(domain, sha1Hex)

				lock.Lock()

				//fmt.Printf("[Worker %d] %s\n", workerID, entry.Name)
				//fmt.Printf("SHA1: %s\n", sha1Hex)
				if content != nil {
					//fmt.Printf("Content: %s\n", string(content))

					writeContent(parseDomain, entry.Name, content)

				}
				lock.Unlock()

			}
		}(i)
	}

	wg.Wait()
	fmt.Println("Done processing entries")
}

func writeContent(rootDir string, nameFile string, content []byte) error {
	// Construct full directory path and file path using safe path joining
	filePath := filepath.Join(rootDir, nameFile)
	fileDir := filepath.Dir(filePath)

	// Ensure the parent directory exists
	if _, err := os.Stat(fileDir); err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(fileDir, 0755); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", fileDir, err)
			}
		} else {
			return fmt.Errorf("error checking directory %s: %w", fileDir, err)
		}
	}

	// Write the file
	if err := os.WriteFile(filePath, content, 0644); err != nil {
		return fmt.Errorf("failed to write file %s: %w", filePath, err)
	}

	return nil
}

func getGitObject(domain, sha1 string) []byte {

	if len(sha1) < 2 {
		return nil
	}

	objectURL := fmt.Sprintf("%s/objects/%s/%s", domain, sha1[:2], sha1[2:])
	resp, err := http.Get(objectURL)

	if err != nil {
		fmt.Printf("Error fetching object %s: %v\n", sha1, err)
		return nil
	}

	if resp.StatusCode != 200 {
		fmt.Printf("Object %s not found (status: %d)\n", sha1, resp.StatusCode)
		return nil
	}

	zlibReader, err := zlib.NewReader(resp.Body)

	if err != nil {
		fmt.Printf("Error creating zlib reader for %s: %v\n", sha1, err)
	}

	defer zlibReader.Close()

	rawData, err := io.ReadAll(zlibReader)
	if err != nil {
		fmt.Printf("Error reading decompressed content for %s: %v\n", sha1, err)
		return nil
	}

	return cleanGitObject(rawData)
}

func cleanGitObject(data []byte) []byte {
	nullIndex := bytes.IndexByte(data, 0)
	if nullIndex == -1 {
		fmt.Println("Warning: No null byte found in Git object")
		return data
	}
	return data[nullIndex+1:]
}
