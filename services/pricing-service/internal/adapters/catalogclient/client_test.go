package catalogclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/httpclient"
)

func TestPublishedProduct(t *testing.T) {
	id := uuid.New()
	status := "published"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/catalog/products/"+id.String() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","code":"ROSHAN-AIRTIME-100","type":"airtime","operator_code":"ROSHAN",
			"name_fa":"a","name_prs":"b","name_en":"c","face_value":{"amount":10000,"currency":"AFN"},
			"data_mb":null,"validity_days":null,"status":"` + status + `"}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: httpclient.New(httpclient.Options{})}

	p, err := c.PublishedProduct(context.Background(), id)
	if err != nil || p == nil || p.FaceValue.Amount != 10000 || p.Snapshot.OperatorCode != "ROSHAN" {
		t.Fatalf("%+v %v", p, err)
	}
	if p, err := c.PublishedProduct(context.Background(), uuid.New()); p != nil || err != nil {
		t.Fatalf("missing product: %+v %v", p, err)
	}
	status = "draft"
	if p, err := c.PublishedProduct(context.Background(), id); p != nil || err != nil {
		t.Fatalf("draft: %+v %v", p, err)
	}
	srv.Close()
	if _, err := c.PublishedProduct(context.Background(), id); err == nil {
		t.Fatal("expected error when catalog is down")
	}
}
