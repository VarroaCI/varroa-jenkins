package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	yamlv2 "go.yaml.in/yaml/v2"
	"sigs.k8s.io/yaml"
)

// readControllerFile reads the one Controller of a YAML or JSON file, or of
// stdin for "-". It refuses a file with more than one object, and an object of
// another kind. An absent, null, or empty kind is allowed, because the API adds
// it.
//
// The Controller is always decoded from the bytes of the file. A document that
// is encoded again can change a block scalar.
func readControllerFile(path string) (map[string]any, error) {
	data, err := readStdinOrFile(path)
	if err != nil {
		return nil, err
	}
	objects, err := countYAMLObjects(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse YAML: %w", err)
	}
	if objects > 1 {
		return nil, usagef("the file holds %d objects, and this command reads one Controller: use kubectl apply -f to create each object of the file", objects)
	}

	// yaml.Unmarshal reads the first document. While that document is empty, the
	// loop cuts the file at the next separator. An empty document holds no block
	// scalar, so the cut never falls inside a value.
	var doc map[string]any
	for objects == 1 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("failed to parse YAML: %w", err)
		}
		if len(doc) > 0 {
			break
		}
		i := bytes.Index(data, []byte("\n---"))
		if i < 0 {
			break
		}
		data = data[i+1:]
	}
	if len(doc) == 0 {
		return nil, usagef("the file holds no Controller")
	}
	if kind := doc["kind"]; kind != nil && kind != "" && kind != "Controller" {
		return nil, usagef("the file holds an object of the kind %q, not %q", fmt.Sprint(kind), "Controller")
	}
	return doc, nil
}

// countYAMLObjects counts the documents of data that are not empty. It uses the
// parser of sigs.k8s.io/yaml, so it accepts each document that yaml.Unmarshal
// accepts.
func countYAMLObjects(data []byte) (int, error) {
	count := 0
	dec := yamlv2.NewDecoder(bytes.NewReader(data))
	for {
		var doc any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return count, nil
		} else if err != nil {
			return 0, err
		}
		if m, ok := doc.(map[any]any); doc != nil && (!ok || len(m) > 0) {
			count++
		}
	}
}
