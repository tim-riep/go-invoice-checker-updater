package updater_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"sync"

	updater "github.com/tim-riep/go-invoice-checker-updater"
)

// store keeps everything in memory. A real application writes to its database
// or to files.
type store struct{ m sync.Map }

func (s *store) Load(_ context.Context, key string) ([]byte, error) {
	if data, ok := s.m.Load(key); ok {
		return data.([]byte), nil
	}
	return nil, fs.ErrNotExist
}

func (s *store) Save(_ context.Context, key string, data []byte) error {
	s.m.Store(key, data)
	return nil
}

// ask stands for the user interface of the application.
func ask(question string) updater.Decision {
	fmt.Println(question)
	return updater.AcceptAlways
}

func Example() {
	ctx := context.Background()
	u, err := updater.New(updater.Config{Store: &store{}, Engine: "1.3"})
	if err != nil {
		log.Fatal(err)
	}

	// Once in a while: look for updates. A new major has to be confirmed.
	status, err := u.Update(ctx)
	if err != nil {
		log.Print(err) // the release in use stays
	}
	if status != nil && status.NewMajor != nil && ask(fmt.Sprint("Use these checks? ", status.NewMajor.New)) != updater.Deny {
		if _, err := u.Confirm(ctx, *status.NewMajor); err != nil {
			log.Fatal(err)
		}
	}

	// For a document: which checks apply?
	release, err := u.Release(ctx)
	if err != nil {
		log.Fatal(err)
	}
	syntax := release.SyntaxOf("urn:oasis:names:specification:ubl:schema:xsd:Invoice-2", "Invoice")
	if syntax == nil {
		log.Fatal("unknown kind of document")
	}
	selection, err := release.Select(updater.Query{
		Application: syntax.Application,
		Syntax:      syntax.ID,
		Identifier:  "urn:cen.eu:en16931:2017", // BT-24
		Date:        "2026-12-01",              // the day it was received
		Country:     "DE",
	})
	if err != nil {
		log.Fatal(err)
	}

	// Get their files. What is not in the store yet needs consent.
	bundles, err := u.Fetch(ctx, selection.Items)
	var required *updater.LicenseRequiredError
	if errors.As(err, &required) {
		var answers []updater.Answer
		for _, license := range required.Licenses {
			text, err := u.LicenseText(ctx, license)
			if err != nil {
				log.Fatal(err)
			}
			answers = append(answers, text.Answer(ask(string(text.Text))))
		}
		bundles, err = u.Fetch(ctx, selection.Items, answers...)
	}
	if err != nil {
		log.Fatal(err)
	}
	for _, bundle := range bundles {
		for _, artifact := range bundle.Artifacts {
			fmt.Println(bundle.Item, artifact.Type, artifact.Entry)
		}
	}
}
