# GoDumpster

A Go tool for dumping Git repositories from web servers by downloading and reconstructing files from exposed `.git` directories.

## Overview

GoDumpster downloads and parses Git index files from web-exposed `.git` directories, then reconstructs the original repository files by fetching Git objects. This is useful for security research and recovering source code from misconfigured web servers.

## Features

- Downloads and parses Git index files
- Concurrent object fetching with configurable worker count
- Automatic decompression of zlib-compressed Git objects
- Reconstructs original file structure
- Handles UTF-8 encoded file paths
- Supports Git index versions 2 and 3

## Installation

```bash
git clone git@github.com:Joelp03/goDumpster.git
cd godumpster
go mod tidy
go build -o godumpster main.go
```

## Usage

### Basic Usage

```bash
./godumpster -u http://example.com/.git
```

### Advanced Usage

```bash
# Specify output directory
./godumpster -u http://example.com/.git -o /path/to/output

# Use custom number of workers (default: 10)
./godumpster -u http://example.com/.git --workers 20
```

### Command Line Options

- `-u, --url`: Target Git URL (required)
- `-o, --output-dir`: Output directory (default: current directory)
- `--workers`: Number of concurrent workers (default: 10)

## How It Works

1. **Index Download**: Fetches the Git index file from `/.git/index`
2. **Index Parsing**: Parses the binary index format to extract file entries
3. **Object Fetching**: Downloads Git objects using SHA-1 hashes from `/.git/objects/`
4. **Decompression**: Decompresses zlib-compressed Git objects
5. **File Reconstruction**: Writes original files to the output directory

## Example Output

```
[+] Starting dump from http://example.com/.git
[+] Fetching http://example.com/.git/index
[+] Output directory: /home/user/example.com
[+] Git index version: 2, entries: 15
[+] Found 15 entries in index
[Worker 1] Writing README.md
[Worker 2] Writing main.go
[Worker 3] Writing config.json
[+] Dump completed successfully.
```

## Security Considerations

This tool is intended for:
- Security research and penetration testing
- Recovering your own repositories from backups
- Educational purposes

**Always ensure you have permission to access the target server.**

## Dependencies

- `github.com/alexflint/go-arg` - Command line argument parsing

Install dependencies:
```bash
go mod tidy
```

## Technical Details

### Git Index Format

The tool supports Git index file format versions 2 and 3, parsing:
- File metadata (timestamps, permissions)
- SHA-1 object hashes
- File paths with UTF-8 encoding
- Proper 8-byte alignment padding

### Concurrent Processing

Uses a worker pool pattern with configurable concurrency to efficiently download multiple Git objects in parallel while avoiding overwhelming the target server.

## License

This project is for educational and security research purposes. Use responsibly and only on systems you own or have explicit permission to test.