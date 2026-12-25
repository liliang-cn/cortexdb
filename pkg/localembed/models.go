package localembed

// Models lists the models, the recommended one first.
//
// Chosen by what they add to a search by words, over LoCoMo (1,536 questions
// about English conversations) and 200 questions of MIRACL's Chinese set: the
// share with a right text among the first ten went from 62.5% to 70.2% and
// from 70% to 96.5% with the first, and to 71.9% and 62% with the second.
//
// The floors sit below the weakest right answer that came first over those and
// this repository's own sets (0.62-0.78 and 0.59-0.63, with one or two
// below them), and above most of what a question about something else reaches.
//
// The files are pinned to a revision and their hashes checked against the ones
// Hugging Face records for it.
func Models() []Model {
	return []Model{
		{
			Name:           "granite-embedding-107m-multilingual",
			Alias:          "multilingual",
			Summary:        "for Chinese, or more than one language",
			Languages:      "Arabic, Chinese, Czech, Dutch, English, French, German, Italian, Japanese, Korean, Portuguese, Spanish",
			License:        "Apache-2.0",
			Repo:           "ibm-granite/granite-embedding-107m-multilingual",
			Revision:       "d6cffd338414d6a1c1f5decfad5fec62eebc90d5",
			Dim:            384,
			memoryFloor:    0.65,
			knowledgeFloor: 0.65,
			Files: []File{
				{"config.json", 697, "aa3b6a5d1d6efeacdb844fb8ba773556463af2195003ad5e70a6f014d11be9cf"},
				{"sentencepiece.bpe.model", 5069051, "cfc8146abe2a0488e9e2a0c56de7952f7c11ab059eca145a0a727afce0db2865"},
				{"model.safetensors", 214000232, "ae6f20cc5dc433041118c900b652d87532e1335dade78c37765f0b94d1161283"},
			},
		},
		{
			Name:           "bge-small-en-v1.5",
			Alias:          "english",
			Summary:        "for a brain that is all in English",
			Languages:      "English",
			License:        "MIT",
			Repo:           "BAAI/bge-small-en-v1.5",
			Revision:       "5c38ec7c405ec4b44b94cc5a9bb96e735b38267a",
			Dim:            384,
			lowerCase:      true,
			queryPrefix:    "Represent this sentence for searching relevant passages: ",
			memoryFloor:    0.60,
			knowledgeFloor: 0.60,
			Files: []File{
				{"config.json", 743, "094f8e891b932f2000c92cfc663bac4c62069f5d8af5b5278c4306aef3084750"},
				{"vocab.txt", 231508, "07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3"},
				{"model.safetensors", 133466304, "3c9f31665447c8911517620762200d2245a2518d6e7208acc78cd9db317e21ad"},
			},
		},
	}
}
