package connectors

// Guides of the engine connectors besides Claude and Codex (engines.go).
// Category "engine" puts them in the Setup view's engine step.
func init() {
	guides["gemini"] = Guide{
		Title: "Gemini API key", Category: "engine",
		Purpose: "Runs Gemini CLI agents with a Gemini API key (pay per use). On the server every Gemini run uses this key.",
		Steps: []string{
			"Open Google AI Studio and sign in with the Google account that should be billed.",
			"Get API key, Create API key (in a project with billing if you want more than the free tier).",
			"Paste the key below. Test lists the models (a free call, nothing is generated).",
		},
		Links:       []Link{{Label: "Google AI Studio API keys", URL: "https://aistudio.google.com/apikey"}},
		SecretLabel: "Gemini API key", SecretHint: "starts with AIza",
	}
	guides["deepseek"] = Guide{
		Title: "DeepSeek API key", Category: "engine",
		Purpose: "Runs Claude Code against DeepSeek's Anthropic-compatible API (profile deepseek), a cheaper fallback for routine work.",
		Steps: []string{
			"Sign in to the DeepSeek platform and top up the balance (the API is prepaid).",
			"API keys, Create new API key; copy it at once (it is shown once).",
			"Paste the key below. Test lists the models (a free call).",
		},
		Links:       []Link{{Label: "DeepSeek API keys", URL: "https://platform.deepseek.com/api_keys"}},
		SecretLabel: "DeepSeek API key", SecretHint: "starts with sk-",
	}
	guides["openrouter"] = Guide{
		Title: "OpenRouter API key", Category: "engine",
		Purpose: "Gives OpenCode (and Claude Code profiles) access to many providers' models through one key and one bill.",
		Steps: []string{
			"Sign in to OpenRouter and add credits.",
			"Settings, API Keys, Create Key; set a credit limit on the key so a runaway run stops there.",
			"Paste the key below. Test shows what it used and what is left of its limit.",
		},
		Links:       []Link{{Label: "OpenRouter API keys", URL: "https://openrouter.ai/settings/keys"}},
		SecretLabel: "OpenRouter API key", SecretHint: "starts with sk-or-",
	}
	guides["google-login"] = Guide{
		Title: "Gemini CLI Google login", Category: "engine",
		Purpose: "Lets Gemini CLI on your Mac run with your Google account's plan instead of an API key.",
		Login: &Login{
			Command: "gemini   # then choose Login with Google and finish in the browser",
			Why: "This login lives in Gemini CLI's own files on your Mac and is made by Gemini CLI itself, so Baton cannot start it from the browser. " +
				"The server never uses it: agents there could copy its refresh token, so the VM uses the Gemini API key.",
		},
	}
	guides["antigravity"] = Guide{
		Title: "Antigravity login", Category: "engine",
		Purpose: "Lets Antigravity CLI on your Mac run agents with your Google account.",
		Login: &Login{
			Command: "agy login",
			Why: "Antigravity keeps its login in the macOS keychain, which only the CLI itself can write, so run this in a terminal on the Mac. " +
				"The server never uses it; the VM runs Gemini with its API key.",
		},
	}
}
