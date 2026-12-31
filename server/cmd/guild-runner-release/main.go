// guild-runner-release signs one immutable platform artifact with an offline Ed25519 seed.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"guild.dev/server/pkg/connectorrelease"
)

func main() {
	platform := flag.String("platform", "", "GOOS-GOARCH")
	version := flag.String("version", "", "positive monotonic release number")
	out := flag.String("out", "", "release root")
	printKey := flag.Bool("public-key", false, "print the public key only")
	flag.Parse()
	if !*printKey && (!regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`).MatchString(*platform) || *out == "" || flag.NArg() != 1) {
		log.Fatal("usage: guild-runner-release -platform GOOS-GOARCH -version N -out DIR FILE")
	}
	seedPath := os.Getenv("GUILD_RUNNER_SEED_FILE")
	if seedPath == "" {
		log.Fatal("GUILD_RUNNER_SEED_FILE is required")
	}
	seedRoot, err := os.OpenRoot(filepath.Dir(seedPath))
	if err != nil {
		log.Fatal(err)
	}
	defer seedRoot.Close()
	raw, err := seedRoot.ReadFile(filepath.Base(seedPath))
	if err != nil {
		log.Fatal(err)
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		log.Fatal("expected base64 Ed25519 seed")
	}
	key := ed25519.NewKeyFromSeed(seed)
	if *printKey {
		fmt.Println(base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return
	}
	f, err := os.Open(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	m, err := connectorrelease.Sign(*platform, *version, f, key)
	if err != nil {
		log.Fatal(err)
	}
	dir := filepath.Join(*out, *platform)
	if err = os.MkdirAll(dir, 0755); err != nil {
		log.Fatal(err)
	}
	if _, err = f.Seek(0, 0); err != nil {
		log.Fatal(err)
	}
	artifact, err := os.OpenFile(filepath.Join(dir, m.Version+".bin"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		log.Fatal(err)
	}
	err = m.Copy(artifact, f)
	if closeErr := artifact.Close(); closeErr != nil {
		log.Fatal(closeErr)
	}
	if err != nil {
		log.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		log.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer root.Close()
	if err = root.WriteFile(m.Version+".json", data, 0644); err != nil {
		log.Fatal(err)
	}
	tmp, err := os.CreateTemp(dir, "latest-*")
	if err != nil {
		log.Fatal(err)
	}
	if _, err = tmp.Write(data); err != nil {
		log.Fatal(err)
	}
	if err = tmp.Chmod(0644); err != nil {
		log.Fatal(err)
	}
	if err = tmp.Close(); err != nil {
		log.Fatal(err)
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dir, "latest.json")); err != nil {
		log.Fatal(err)
	}
	log.Printf("GUILD_RUNNER_PUBLIC_KEY=%s", base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
}
