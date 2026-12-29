package main

func post034PollBoard(title string) map[string]any {
	return postControlsBlueprint("task_board", title, map[string]any{"board_framing": "poll"}, []any{
		map[string]any{"key": "options", "owner": "post", "type": "core.poll_option", "name": "default",
			"settings": map[string]any{"question": "Which option?", "allow_add": false},
			"values": []any{
				map[string]any{"key": "one", "value": "First", "sort_order": 0, "settings": map[string]any{}},
				map[string]any{"key": "two", "value": "Second", "sort_order": 1, "settings": map[string]any{}},
			}},
	})
}
