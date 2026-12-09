package graphql

import (
	"net/http"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
)

func NewServerWithExtensionsForTest(es graphql.ExecutableSchema, extensions []graphql.HandlerExtension) http.Handler {
	srv := handler.New(es)
	srv.AddTransport(writtenOnce{})
	srv.SetErrorPresenter(ErrorPresenter)
	return registerServer(srv, extensions)
}
