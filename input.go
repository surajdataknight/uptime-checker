package main

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

func readTargets(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var targets []string
	scanner := bufio.NewScanner(file)
	line := 0
	for scanner.Scan() {
		line++
		text := scanner.Text()
		if line == 1 {
			// powershell 5.1 Set-Content -Encoding UTF8 starts the file with a byte-order mark
			text = strings.TrimPrefix(text, "\uFEFF")
		}
		target := strings.TrimSpace(text)
		if target == "" || strings.HasPrefix(target, "#") {
			continue
		}
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || strings.Contains(target, "#") {
			return nil, fmt.Errorf("%s:%d: expected an absolute HTTP(S) URL with a hostname and no credentials or fragment", path, line)
		}
		if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
			number, err := strconv.ParseUint(port, 10, 16)
			if err != nil || number == 0 {
				return nil, fmt.Errorf("%s:%d: expected a port number from 1 to 65535", path, line)
			}
		}
		targets = append(targets, target)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s:%d: %w", path, line+1, err)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%s: no URLs found", path)
	}
	return targets, nil
}
