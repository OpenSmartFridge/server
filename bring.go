package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"smartfridge/database"
	"strconv"
	"strings"
)

type BringService struct {
	Repo      *database.RecipeRepository
	SecretKey []byte
	BaseURL   string
}

func (b *BringService) signId(recipeId int) string {
	mac := hmac.New(sha256.New, b.SecretKey)
	mac.Write([]byte(strconv.Itoa(recipeId)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (b *BringService) verifyId(recipeId int, sig string) bool {
	expected := b.signId(recipeId)
	return hmac.Equal([]byte(expected), []byte(sig))
}

func (b *BringService) GetBringShareURLHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	userId, ok := sessionManager.Get(r.Context(), "id").(int)
	if !ok {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	recipeId, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	recipe, err := b.Repo.GetRecipeById(recipeId)
	if err != nil || recipe.UserId != userId {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		return
	}

	sig := b.signId(recipeId)
	shareUrl := fmt.Sprintf("%s/public/bring/recipe?id=%d&sig=%s", b.BaseURL, recipe.Id, sig)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"shareUrl": shareUrl,
	})
}

var bringHTML = template.Must(template.New("bring").Parse(`<html lang="de">
<head>
  <meta charset="utf-8">
  <title>{{.Title}}</title>
  <script type="application/ld+json">{{.JSONLD}}</script>
</head>
<body></body>
</html>`))

func (b *BringService) PublicRecipeHTMLHandler(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	sig := r.URL.Query().Get("sig")

	if err != nil || !b.verifyId(id, sig) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	recipe, err := b.Repo.GetRecipeById(id)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		return
	}

	ingredients := make([]string, 0, len(recipe.Ingredients))
	for _, ing := range recipe.Ingredients {
		var parts []string
		if ing.Amount > 0 {
			parts = append(parts, strconv.FormatFloat(ing.Amount, 'f', -1, 64))
		}
		if u := strings.TrimSpace(ing.Unit); u != "" {
			parts = append(parts, u)
		}
		if n := strings.TrimSpace(ing.Name); n != "" {
			parts = append(parts, n)
		}
		if len(parts) > 0 {
			ingredients = append(ingredients, strings.Join(parts, " "))
		}
	}

	schema := map[string]any{
		"@context":         "https://schema.org",
		"@type":            "Recipe",
		"name":             recipe.Name,
		"author":           map[string]string{"@type": "Organization", "name": "OpenSmartFridge"},
		"description":      recipe.Description,
		"recipeIngredient": ingredients,
	}

	if recipe.Servings > 0 {
		schema["recipeYield"] = fmt.Sprintf("%d Portionen", recipe.Servings)
	}

	jsonBytes, _ := json.Marshal(schema)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = bringHTML.Execute(w, map[string]any{
		"Title":  recipe.Name,
		"JSONLD": template.JS(jsonBytes),
	})
}
