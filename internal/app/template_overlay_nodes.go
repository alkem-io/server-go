package app

import (
	"encoding/json"
	"fmt"
)

type templateOverlayNode struct {
	value    map[string]json.RawMessage
	children []*templateOverlayNode
	index    int
}

type templateOverlayNodes struct {
	source, supplied map[string]json.RawMessage
	nodes            []map[string]json.RawMessage
	index            int
}

func validateTemplateOverlayNodes(source, supplied map[string]json.RawMessage) (*templateOverlayNodes, error) {
	nodes, original, err := templateOverlayTree(source)
	if err != nil {
		return nil, err
	}
	_, description, err := templateOverlayTree(supplied)
	if err != nil {
		return nil, err
	}
	if err := validateTemplateOverlayNode(original, description, "blueprint.nodes", true); err != nil {
		return nil, err
	}
	return &templateOverlayNodes{source: original.value, supplied: description.value, nodes: nodes, index: original.index}, nil
}

func templateOverlayTree(envelope map[string]json.RawMessage) ([]map[string]json.RawMessage, *templateOverlayNode, error) {
	var root string
	var nodes []map[string]json.RawMessage
	if json.Unmarshal(envelope["root"], &root) != nil || root == "" ||
		json.Unmarshal(envelope["nodes"], &nodes) != nil || len(nodes) == 0 {
		return nil, nil, &ValidationError{Message: "blueprint.nodes", Cause: ErrValidation}
	}
	byKey := make(map[string]*templateOverlayNode, len(nodes))
	for i, value := range nodes {
		var key string
		if json.Unmarshal(value["key"], &key) != nil || key == "" || byKey[key] != nil {
			return nil, nil, &ValidationError{Message: fmt.Sprintf("blueprint.nodes[%d].key", i), Cause: ErrValidation}
		}
		node := &templateOverlayNode{value: value, index: i}
		if key != root {
			var parent string
			if json.Unmarshal(value["parent"], &parent) != nil || byKey[parent] == nil {
				return nil, nil, &ValidationError{Message: fmt.Sprintf("blueprint.nodes[%d].parent", i), Cause: ErrValidation}
			}
			byKey[parent].children = append(byKey[parent].children, node)
		}
		byKey[key] = node
	}
	return nodes, byKey[root], nil
}

func validateTemplateOverlayNode(source, supplied *templateOverlayNode, path string, root bool) error {
	for key, value := range supplied.value {
		field := path + "/" + key
		var err error
		switch key {
		case "key", "parent":
			continue
		case "data":
			if root && rawString(source.value["type"]) == "post" {
				source.value[key], err = overlayPostDefinition(source.value[key], value)
			} else {
				err = validateTemplateOverlayObject(field, source.value[key], value)
			}
		case "profile":
			if root {
				continue
			}
			fallthrough
		default:
			err = validateTemplateOverlayField(field, source.value[key], value)
		}
		if err != nil {
			return err
		}
	}
	if len(supplied.children) == 0 {
		return nil
	}
	if len(source.children) != len(supplied.children) {
		return &ValidationError{Message: path + "/children", Cause: ErrValidation}
	}
	for i, child := range supplied.children {
		if err := validateTemplateOverlayNode(source.children[i], child, fmt.Sprintf("%s/children[%d]", path, i), false); err != nil {
			return err
		}
	}
	return nil
}

func validateTemplateOverlayObject(path string, source, supplied json.RawMessage) error {
	_, omitted, err := templateOverlayFieldValue(supplied)
	if omitted && err == nil {
		return nil
	}
	var original, fields map[string]json.RawMessage
	if json.Unmarshal(source, &original) != nil || json.Unmarshal(supplied, &fields) != nil || fields == nil {
		return &ValidationError{Message: path, Cause: ErrValidation}
	}
	for key, value := range fields {
		if err := validateTemplateOverlayField(path+"/"+key, original[key], value); err != nil {
			return err
		}
	}
	return nil
}
