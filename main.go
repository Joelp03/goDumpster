package main

import (
	"compress/zlib"
	"crypto/sha1"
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

	h := sha1.New()
	io.WriteString(h, "His money is twice tainted:")
	io.WriteString(h, " 'taint yours and 'taint mine.")
	fmt.Printf("testing % x", h.Sum(nil))

	parseDomain := parseURLDomain(domain)

	data := getRequest(domain + "/index")

	if _, err := os.Stat("index"); os.IsNotExist(err) {
		os.WriteFile("index", data, 0755)
	}

	if _, err := os.Stat(parseDomain); os.IsNotExist(err) {
		fmt.Println("creating dir" + parseDomain)
		os.Mkdir(parseDomain, 0755)
	}

	abs_path, _ := filepath.Abs(parseDomain)
	fmt.Println("abs_path: " + abs_path)
	entries := parseIndex("index")

	processEntries(entries, domain)

}

func parseURLDomain(domain string) string {
	domainParts := strings.Split(domain, "/")
	if len(domainParts) < 3 {
		return ""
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

func parseIndex(filePath string) []Entry {

	f, err := os.Open(filePath)
	if err != nil {
		log.Fatalln(err)
		return nil
	}
	defer f.Close()

	header := make([]byte, 12)
	if _, err := io.ReadFull(f, header); err != nil {
		return nil
	}

	if string(header[0:4]) != "DIRC" {
		fmt.Errorf("invalid signature: %s", string(header[0:4]))
		return nil
	}

	version := binary.BigEndian.Uint32(header[4:8])
	if version != 2 && version != 3 {
		fmt.Errorf("unsupported version: %d", version)
		return nil
	}

	entryCount := binary.BigEndian.Uint32(header[8:12])
	fmt.Printf("Version: %d, Entries: %d\n", version, entryCount)

	entries := make([]Entry, 0, entryCount)

	for i := uint32(0); i < entryCount; i++ {
		entry, err := readEntry(f)
		if err != nil {
			return nil
		}
		entries = append(entries, entry)
	}

	fmt.Printf("entries ouput %+v\n:", entries)

	return entries
}

func isValidName(name string) bool {
	return name != "" && !strings.Contains(name, "..")
}

func readEntry(r io.Reader) (Entry, error) {
	var entry Entry
	fixedPart := make([]byte, 62)

	if _, err := io.ReadFull(r, fixedPart); err != nil {
		return entry, err
	}

	copy(entry.SHA1[:], string(fixedPart[40:60]))

	nameBuf := make([]byte, 0, 256)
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
	entry.Name = string(nameBuf)

	length := 62 + len(nameBuf) + 1
	padding := (8 - (length % 8)) % 8

	if padding > 0 {
		padBuf := make([]byte, padding)
		if _, err := io.ReadFull(r, padBuf); err != nil {
			return entry, err
		}
	}

	fmt.Printf("entry read %+v\n", entry)

	return entry, nil
}

func processEntries(entries []Entry, domain string) {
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
				fmt.Printf("[Worker %d] %s\n", workerID, entry.Name)
				fmt.Printf("SHA1: %s\n", sha1Hex)
				if content != nil {
					fmt.Printf("Content: %s\n", string(content))
				}
				fmt.Println("---")
				lock.Unlock()

			}
		}(i)
	}

	wg.Wait()
	fmt.Println("Done processing entries")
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

	content, err := io.ReadAll(zlibReader)
	if err != nil {
		fmt.Printf("Error reading decompressed content for %s: %v\n", sha1, err)
		return nil
	}

	return content
}
