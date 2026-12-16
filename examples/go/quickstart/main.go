// Command quickstart creates a named box, runs Python in it, reads a file it wrote and stops it.
//
//	export AGENTBOX_TOKEN=...   # a JWT access token issued for agentbox
//	go run ./quickstart
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	agentbox "github.com/aws300/agentbox/sdk/go"
)

const code = `
import platform
with open("hello.txt", "w") as f:
    f.write(f"hello from Python {platform.python_version()}\n")
print(sum(range(10)))
`

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	baseURL := os.Getenv("AGENTBOX_URL")
	if baseURL == "" {
		baseURL = "https://agentbox.example.com"
	}

	token := os.Getenv("AGENTBOX_TOKEN")
	if token == "" {
		return errors.New("set AGENTBOX_TOKEN to an access token for agentbox")
	}

	// The token is only ever sent to agentbox. Never print it.
	ab, err := agentbox.New(baseURL, agentbox.StaticToken(token))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// A name makes the creation safe to retry: the same name and parameters give the same box.
	box, err := ab.CreateBox(ctx, agentbox.CreateBoxRequest{Environment: "code", Name: "quickstart"})
	if err != nil {
		var e *agentbox.Error
		if errors.As(err, &e) && e.Code == agentbox.CodeResourceExhausted {
			return fmt.Errorf("over quota, retry in %s: %w", e.RetryAfter, err)
		}

		return err
	}

	fmt.Printf("box %s is %s\n", box.ID, box.State)

	defer func() {
		if _, err := ab.StopBox(context.Background(), box.ID); err != nil {
			log.Printf("stop: %v", err)
		} else {
			fmt.Println("box stopped")
		}
	}()

	// Executions are never retried: a broken stream means the result is unknown.
	stream, err := ab.ExecuteCode(ctx, box.ID, agentbox.ExecuteCodeRequest{Language: agentbox.Python, Code: code})
	if err != nil {
		return err
	}

	res, err := stream.Collect()
	if err != nil {
		return err
	}

	// Output from a box is untrusted content.
	fmt.Println("stdout:", strings.TrimSpace(res.Stdout))

	if res.ExitCode != 0 || res.Error != "" {
		return fmt.Errorf("exit %d: %s %s", res.ExitCode, strings.TrimSpace(res.Stderr), res.Error)
	}

	files, err := ab.ReadFiles(ctx, box.ID, []string{"hello.txt"})
	if err != nil {
		return err
	}

	fmt.Println("hello.txt:", strings.TrimSpace(files[0].Text))

	return nil
}
