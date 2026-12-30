package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getsphericon/integrations/catalog"
)

// unguided are the adapters that name no guide, each with the reason.
var unguided = map[string]string{"make": setupOnly, "n8n": setupOnly, "zapier": setupOnly}

const setupOnly = "the site has no page of its own for it, and the setup sections say what to do"

// guidePage is the address of a guide: a caller shows no other.
var guidePage = regexp.MustCompile(`^https://getsphericon\.com/docs/integrations/[a-z0-9-]+/?$`)

func TestEveryBundledProviderHasACategory(t *testing.T) {
	for id, manifest := range bundled(t, catalog.Options{}) {
		if len(manifest.GetCategories()) == 0 {
			t.Errorf("%s has no category", id)
		}
	}
}

func TestEveryBundledProviderNamesAGuide(t *testing.T) {
	manifests := bundled(t, catalog.Options{})
	for id, manifest := range manifests {
		address := manifest.GetDocumentationUrl()
		if reason, listed := unguided[id]; listed {
			if address != "" {
				t.Errorf("%s is listed as without a guide (%s) and names %q", id, reason, address)
			}
		} else if !guidePage.MatchString(address) {
			t.Errorf("%s names %q, not a page under getsphericon.com/docs/integrations/", id, address)
		}
	}
	for id := range unguided {
		if _, found := manifests[id]; !found {
			t.Errorf("%s is listed as without a guide and is not bundled", id)
		}
	}
}

// The site is asked over the network, so only where CHECK_GUIDES is set: on a release tag and nightly. An
// environment variable and not the live build tag, so that every pull request still compiles the test.
func TestEveryGuideAnswers(t *testing.T) {
	if os.Getenv("CHECK_GUIDES") == "" {
		t.Skip("set CHECK_GUIDES=1 to ask the site for every guide")
	}
	// Short enough that a site that hangs still has each guide named within the 10 minutes of go test.
	client := &http.Client{Timeout: 5 * time.Second}
	for id, manifest := range bundled(t, catalog.Options{}) {
		address := manifest.GetDocumentationUrl()
		if address == "" {
			continue
		}
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			if err := askGuide(t.Context(), client, address, 2*time.Second); err != nil {
				t.Errorf("the guide of %s does not answer: %v", id, err)
			}
		})
	}
}

// askGuide asks for the page at address and follows a redirect within its site only. A timeout or a 5xx
// is asked again after pause, three times in all, so that a passing fault of the site stops no release.
func askGuide(ctx context.Context, client *http.Client, address string, pause time.Duration) error {
	inSite := *client
	inSite.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != via[0].URL.Scheme || request.URL.Host != via[0].URL.Host {
			return fmt.Errorf("redirect off the site to %s", request.URL)
		}
		if len(via) >= 10 {
			return errors.New("more than 10 redirects")
		}
		return nil
	}
	again, err := askOnce(ctx, &inSite, address)
	for range 2 {
		if !again {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		again, err = askOnce(ctx, &inSite, address)
	}
	return err
}

// askOnce reports whether the failure may pass when asked again.
func askOnce(ctx context.Context, client *http.Client, address string) (bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return false, err
	}
	response, err := client.Do(request)
	if err != nil {
		var network net.Error
		return errors.As(err, &network) && network.Timeout(), err
	}
	if err := response.Body.Close(); err != nil {
		return false, err
	}
	if response.StatusCode != http.StatusOK {
		return response.StatusCode >= http.StatusInternalServerError,
			fmt.Errorf("%s answers %s", response.Request.URL, response.Status)
	}
	return false, nil
}

func TestAskingForAGuide(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(elsewhere.Close)
	var asked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := asked.Add(1)
		switch r.URL.Path {
		case "/page/":
		case "/page":
			http.Redirect(w, r, "/page/", http.StatusMovedPermanently)
		case "/away":
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
		case "/flaky":
			if count == 1 {
				w.WriteHeader(http.StatusBadGateway)
			}
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/slow":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)
	client := &http.Client{Timeout: time.Second}
	for _, test := range []struct {
		path    string
		answers bool
		asked   int32
	}{
		{"/page/", true, 1},
		{"/page", true, 2},
		{"/away", false, 1},
		{"/flaky", true, 2},
		{"/down", false, 3},
		{"/slow", false, 3},
		{"/missing", false, 1},
	} {
		asked.Store(0)
		err := askGuide(t.Context(), client, site.URL+test.path, time.Millisecond)
		if (err == nil) != test.answers || asked.Load() != test.asked {
			t.Errorf("%s: asked %d times and returned %v", test.path, asked.Load(), err)
		}
	}
}
