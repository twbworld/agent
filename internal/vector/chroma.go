package vector

import (
	"context"

	chroma "github.com/amikos-tech/chroma-go/pkg/api/v2"
	"github.com/amikos-tech/chroma-go/pkg/embeddings"
)

type chromaClient struct {
	client chroma.Client
}

// NewChromaClient 创建一个新的ChromaDB客户端实例
func NewChromaClient(baseURL, authToken string) (Service, error) {
	clientOptions := []chroma.ClientOption{
		chroma.WithBaseURL(baseURL),
	}

	if authToken != "" {
		provider := chroma.NewTokenAuthCredentialsProvider(authToken, chroma.AuthorizationTokenHeader)
		clientOptions = append(clientOptions, chroma.WithAuth(provider))
	}

	cli, err := chroma.NewHTTPClient(clientOptions...)
	if err != nil {
		return nil, err
	}

	return &chromaClient{client: cli}, nil
}

func (c *chromaClient) Heartbeat(ctx context.Context) error {
	return c.client.Heartbeat(ctx)
}

func (c *chromaClient) Close() error {
	return c.client.Close()
}

type NoOpEmbeddingFunction struct{}

func (f *NoOpEmbeddingFunction) EmbedDocuments(ctx context.Context, texts []string) ([]embeddings.Embedding, error) {
	return make([]embeddings.Embedding, len(texts)), nil
}

func (f *NoOpEmbeddingFunction) EmbedQuery(ctx context.Context, text string) (embeddings.Embedding, error) {
	return nil, nil
}

func (f *NoOpEmbeddingFunction) Name() string {
	return "noop-embedding-function"
}

func (f *NoOpEmbeddingFunction) GetConfig() embeddings.EmbeddingFunctionConfig {
	return embeddings.EmbeddingFunctionConfig{}
}

func (f *NoOpEmbeddingFunction) DefaultSpace() embeddings.DistanceMetric {
	return embeddings.L2
}

func (f *NoOpEmbeddingFunction) SupportedSpaces() []embeddings.DistanceMetric {
	return []embeddings.DistanceMetric{embeddings.L2}
}

func (c *chromaClient) getOrCreateCollection(ctx context.Context, name string) (chroma.Collection, error) {
	return c.client.GetOrCreateCollection(ctx, name, chroma.WithEmbeddingFunctionCreate(new(NoOpEmbeddingFunction)))
}

func (c *chromaClient) Upsert(ctx context.Context, collectionName string, documents []Document) error {
	if len(documents) == 0 {
		return nil
	}

	col, err := c.getOrCreateCollection(ctx, collectionName)
	if err != nil {
		return err
	}

	documentIDs := make([]chroma.DocumentID, len(documents))
	chromaMetadatas := make([]chroma.DocumentMetadata, len(documents))
	chromaEmbeddings := make([]embeddings.Embedding, len(documents))

	for i, doc := range documents {
		documentIDs[i] = chroma.DocumentID(doc.ID)
		chromaMetadatas[i] = chroma.NewMetadataFromMap(doc.Metadata)
		chromaEmbeddings[i] = embeddings.NewEmbeddingFromFloat32(doc.Embedding)
	}

	return col.Upsert(
		ctx,
		chroma.WithIDs(documentIDs...),
		chroma.WithMetadatas(chromaMetadatas...),
		chroma.WithEmbeddings(chromaEmbeddings...),
	)
}

func (c *chromaClient) DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	col, err := c.getOrCreateCollection(ctx, collectionName)
	if err != nil {
		return 0, err
	}

	docIDs := make([]chroma.DocumentID, len(ids))
	for i, id := range ids {
		docIDs[i] = chroma.DocumentID(id)
	}

	err = col.Delete(ctx, chroma.WithIDsDelete(docIDs...))
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

func (c *chromaClient) GetAllIDs(ctx context.Context, collectionName string) ([]string, error) {
	col, err := c.getOrCreateCollection(ctx, collectionName)
	if err != nil {
		return nil, err
	}

	results, err := col.Get(ctx, chroma.WithIncludeGet(chroma.IncludeURIs))
	if err != nil {
		return nil, err
	}

	rawIDs := results.GetIDs()
	ids := make([]string, len(rawIDs))
	for i, id := range rawIDs {
		ids[i] = string(id)
	}
	return ids, nil
}

func (c *chromaClient) Search(ctx context.Context, collectionName string, queryEmbedding []float32, limit *uint64, scoreThreshold *float32) ([]SearchResult, error) {
	col, err := c.getOrCreateCollection(ctx, collectionName)
	if err != nil {
		return nil, err
	}

	if limit == nil || *limit == 0 {
		limit = new(uint64(1))
	}

	qr, err := col.Query(
		ctx,
		chroma.WithQueryEmbeddings(embeddings.NewEmbeddingFromFloat32(queryEmbedding)),
		chroma.WithNResults(int(*limit)),
		chroma.WithInclude(chroma.IncludeMetadatas, chroma.IncludeDistances),
	)
	if err != nil || qr.CountGroups() == 0 {
		return nil, err
	}

	distancesGroups := qr.GetDistancesGroups()
	metadatasGroups := qr.GetMetadatasGroups()
	if len(distancesGroups) < 1 || len(metadatasGroups) < 1 {
		return nil, nil
	}

	distances := distancesGroups[0]
	metadatas := metadatasGroups[0]

	results := make([]SearchResult, 0, len(distances))
	for i := range distances {
		metaMap := make(map[string]any, 3)
		if ans, ok := metadatas[i].GetString("answer"); ok {
			metaMap["answer"] = ans
		}
		if q, ok := metadatas[i].GetString("question"); ok {
			metaMap["question"] = q
		}
		if sid, ok := metadatas[i].GetFloat("source_id"); ok {
			metaMap["source_id"] = int64(sid)
		}

		results = append(results, SearchResult{
			Metadata:   metaMap,
			Similarity: float32(1.0 / (1.0 + distances[i])),
		})
	}
	return results, nil
}
