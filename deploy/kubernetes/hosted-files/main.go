// guild-files transfers Thread attachments using Substrate's egress credentials.
package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxFile = 64 << 20
const filesPath = "/api/v1/internal/hosted-files"

var idPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

type attachment struct {
	ID      string `json:"id"`
	Name    string `json:"filename"`
	Size    int64  `json:"size_bytes"`
	Current bool   `json:"current"`
}

type listing struct {
	Command string       `json:"command_id"`
	Files   []attachment `json:"files"`
}

var client = http.Client{
	Timeout:       45 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func request(method, target string, data io.Reader, size int64) (io.ReadCloser, error) {
	req, err := http.NewRequest(method, target, data)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "actor")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("Guild file request returned HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func list(base string) (listing, error) {
	var files listing
	body, err := request(http.MethodGet, base, nil, 0)
	if err != nil {
		return files, err
	}
	defer body.Close()
	err = json.NewDecoder(io.LimitReader(body, 16<<20)).Decode(&files)
	if err != nil {
		return files, err
	}
	if !idPattern.MatchString(files.Command) {
		return files, errors.New("invalid Guild command ID")
	}
	return files, nil
}

func stage(base string, root *os.Root, command string, file attachment) error {
	if !idPattern.MatchString(file.ID) || !filepath.IsLocal(file.Name) ||
		filepath.Base(file.Name) != file.Name || strings.HasPrefix(file.Name, ".") ||
		file.Size < 0 || file.Size > maxFile {
		return errors.New("invalid attachment metadata")
	}
	dir := filepath.Join(command, file.ID)
	if err := root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	dest := filepath.Join(dir, file.Name)
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	partial := fmt.Sprintf("%s.%x.partial", dest, suffix)
	body, err := request(http.MethodGet, base+"/"+file.ID, nil, 0)
	if err != nil {
		return err
	}
	defer body.Close()
	out, err := root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(partial)
	written, copyErr := io.Copy(out, io.LimitReader(body, file.Size+1))
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if written != file.Size {
		return errors.New("attachment size differs from its metadata")
	}
	if err := root.Rename(partial, dest); err != nil {
		return err
	}
	fmt.Println(filepath.Join(root.Name(), dest))
	return nil
}

func send(base string, command string, input string) error {
	rootPath, err := os.Getwd()
	if err != nil {
		return err
	}
	if filepath.IsAbs(input) {
		staging := filepath.Join("/tmp/attachments", command)
		if rel, err := filepath.Rel(staging, input); err == nil && filepath.IsLocal(rel) {
			rootPath = staging
		}
		input, err = filepath.Rel(rootPath, input)
	}
	if err != nil || !filepath.IsLocal(input) {
		return errors.New("use a file inside the workspace or the current attachment directory")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := root.Open(input)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return errors.New("only regular files up to 64 MiB can be sent")
	}
	name := filepath.Base(input)
	contentType := strings.Split(mime.TypeByExtension(filepath.Ext(name)), ";")[0]
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	query := url.Values{"filename": {name}, "content_type": {contentType}}
	body, err := request(http.MethodPost, base+"/"+command+"?"+query.Encode(), file, info.Size())
	if err != nil {
		return err
	}
	defer body.Close()
	var result attachment
	if err := json.NewDecoder(io.LimitReader(body, 16<<10)).Decode(&result); err != nil {
		return err
	}
	if !idPattern.MatchString(result.ID) {
		return errors.New("invalid returned attachment ID")
	}
	fmt.Println(result.ID)
	return nil
}

func run(args []string) error {
	if len(args) < 2 || len(args) > 3 || len(args) == 2 && args[1] != "stage" && args[1] != "list" || len(args) == 3 && args[1] != "fetch" && args[1] != "send" {
		return errors.New("usage: guild-files ORIGIN {list|stage|fetch ATTACHMENT_ID|send PATH}")
	}
	origin, err := url.Parse(args[0])
	if err != nil || origin == nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" ||
		origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return errors.New("expected an HTTP(S) origin")
	}
	base := origin.String() + filesPath
	files, err := list(base)
	if err != nil {
		return err
	}
	if args[1] == "list" {
		return json.NewEncoder(os.Stdout).Encode(files)
	}
	if args[1] == "send" {
		return send(base, files.Command, args[2])
	}
	const staging = "/tmp/attachments"
	if err := os.MkdirAll(staging, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range files.Files {
		if args[1] == "fetch" && file.ID == args[2] {
			return stage(base, root, files.Command, file)
		}
		if args[1] == "stage" && file.Current {
			if err := stage(base, root, files.Command, file); err != nil {
				return err
			}
		}
	}
	if args[1] == "fetch" {
		return errors.New("attachment is not available in this Thread")
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
