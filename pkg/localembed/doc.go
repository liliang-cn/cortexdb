// Package localembed runs small sentence-embedding models inside the process:
// no API key, no second program, no CGO.
//
// CortexDB searches by meaning as well as by words when it has an embedder.
// Until this package that took a service — OpenAI, or an Ollama running beside
// it — which is one more thing to install and keep up, and a brain without one
// answers by words alone. The models here are the small ones (90 to 470 MB)
// that read a question in tens of milliseconds on a laptop's CPU.
//
// Nothing is downloaded unless asked for. Model.Install fetches the files of
// one pinned revision and checks them against the SHA-256 recorded in this
// package, so what runs is what was measured; after that a model works offline.
//
//	m, _ := localembed.Find("bge-small-en-v1.5")
//	if err := m.Install(ctx, localembed.InstallOptions{}); err != nil { ... }
//	e, err := m.Open()
//	db, err := cortexdb.Open(cfg, cortexdb.WithEmbedder(e))
//
// The models are BERT and XLM-RoBERTa encoders in the layout Hugging Face
// distributes them in (safetensors weights, a WordPiece or SentencePiece
// vocabulary). The weights are mapped rather than read, so several agent
// sessions on one machine share one copy in memory.
package localembed
