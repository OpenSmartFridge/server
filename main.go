package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"smartfridge/database"
	"smartfridge/llm"
	"smartfridge/ratelimiter"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alexedwards/argon2id"
	"github.com/alexedwards/scs/postgresstore"
	"github.com/alexedwards/scs/v2"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"github.com/pressly/goose/v3"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"
	"github.com/zeebo/xxh3"
	"golang.org/x/time/rate"
)

const defaultPort = "8000"

//go:embed frontend/dist
var smartfridgeApp embed.FS

//go:embed migrations/*.sql
var embedMigrations embed.FS

var ctx = context.Background()

var rootCmd = &cobra.Command{
	Use:   "smartfridge",
	Short: "Smartfridge Server",
	Run: func(cmd *cobra.Command, args []string) {
		runServer()
	},
}

var toggleAdminCmd = &cobra.Command{
	Use:   "chadm [username]",
	Short: "Toggle admin",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		username := args[0]

		err := godotenv.Load()
		if err != nil {
			log.Println("no .env; using system environment variables")
		}

		dbConnection, err := sql.Open("postgres", os.Getenv("DATABASE_URL"))
		if err != nil {
			log.Fatal(err)
		}
		defer func(dbConnection *sql.DB) {
			err := dbConnection.Close()
			if err != nil {
				log.Fatal(err)
			}
		}(dbConnection)

		userRepository := &database.UserRepository{
			Db: dbConnection,
		}

		userId, err := userRepository.GetUserId(username)
		if err != nil {
			log.Fatal(err)
		}

		err = userRepository.ToggleAdmin(userId)
		if err != nil {
			log.Fatal(err)
		}

		log.Println("User toggled admin status from user: ", username)
		return nil
	},
}

var sessionManager *scs.SessionManager

var openFoodFactsURL = "https://world.openfoodfacts.net/api/v2/product/%s%s"

type ApiResponse struct {
	Code    string `json:"code"`
	Status  int    `json:"status"`
	Verbose string `json:"status_verbose"`
	Product struct {
		ProductName string `json:"product_name"`
	} `json:"product"`
}

func runMigrations(db *sql.DB) error {
	goose.SetBaseFS(embedMigrations)

	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}

	return goose.Up(db, "migrations")
}

func GetOutboundIP() net.IP {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		err := conn.Close()
		if err != nil {
			log.Println(err)
		}
	}()

	localAddr := conn.LocalAddr().(*net.UDPAddr)

	return localAddr.IP
}

func createUser(userRepository *database.UserRepository, username string, password string) error {
	hash, err := argon2id.CreateHash(password, argon2id.DefaultParams)
	if err != nil {
		return err
	}

	user := database.User{
		Username:     username,
		PasswordHash: hash,
	}

	err = userRepository.CreateUser(&user)

	return err
}

func BuildRecipePrompt(products []database.Product, diet sql.NullString) string {
	var builder strings.Builder

	builder.WriteString(`
You are a recipe assistant for a smart refrigerator.

Create a suitable recipe using the available products.
Consider the dietary requirements if any are provided.

Rules:
- Use as many of the available products as reasonably possible.
- Only use products from the provided list.
- Basic ingredients such as salt, pepper, oil, and water may be used.
- The recipe must be realistic and practical to prepare.
- Strictly follow the dietary requirements.
- Respond exclusively with valid JSON.
- Do not use Markdown.
- Do not include any text outside the JSON.

The response must have exactly this structure:

{
  "name": "string",
  "description": "string",
  "ingredients": [
    {
      "name": "string",
      "amount": 0,
      "unit": "string"
    }
  ],
  "steps": [
    "string"
  ],
  "servings": 0
}
`)

	if diet.Valid && diet.String != "" {
		builder.WriteString("\nDietary requirements:\n")
		builder.WriteString(diet.String)
		builder.WriteString("\n")
	}

	builder.WriteString("\nAvailable products:\n")
	for pi := range products {
		builder.WriteString("- ")
		builder.WriteString(products[pi].Name)
		builder.WriteString("\n")
	}

	builder.WriteString("\nLanguage:\n")
	builder.WriteString(os.Getenv("LLM_LANGUAGE"))

	return builder.String()
}

func DeleteUser(userRepository *database.UserRepository, recipeRepository *database.RecipeRepository, productRepository *database.ProductRepository, apiRepository *database.ApiRepository, id int) error {
	err := userRepository.DeleteUser(id)
	if err != nil {
		return err
	}

	err = recipeRepository.DeleteRecipes(id)
	if err != nil {
		return err
	}

	err = productRepository.DeleteProducts(id)
	if err != nil {
		return err
	}

	err = apiRepository.DeleteApiKey(id)
	if err != nil {
		return err
	}

	return nil
}

func fetchProductNameFromBarcode(barcode string) (string, error) {
	url := fmt.Sprintf(openFoodFactsURL, barcode, "?fields=product_name")

	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer func(Body io.ReadCloser) {
		err := Body.Close()
		if err != nil {

		}
	}(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	var apiResponse ApiResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		return "", err
	}

	if apiResponse.Status != 1 {
		return "", errors.New("product not found")
	}

	return apiResponse.Product.ProductName, nil
}

func initNotificationCronjob(productRepository *database.ProductRepository, notificationRepository *database.NotificationRepository) error {
	loc, _ := time.LoadLocation(os.Getenv("TIMEZONE"))

	c := cron.New(cron.WithLocation(loc), cron.WithSeconds())

	for crontime := range strings.SplitSeq(os.Getenv("NOTIFICATION_CRON"), ";") {
		_, err := c.AddFunc(crontime, func() {
			err := checkForProductExpire(productRepository, notificationRepository)
			if err != nil {
				log.Println(err)
			}
		})
		if err != nil {
			return err
		}
	}

	c.Start()

	return nil
}

func checkForProductExpire(productRepository *database.ProductRepository, notificationRepository *database.NotificationRepository) error {
	users, err := notificationRepository.GetUsers()
	if err != nil {
		return err
	}

	for ui := range users {
		products, err := productRepository.CheckForProductExpire(users[ui])
		if err != nil {
			return err
		}

		for pi := range products {

			notification := &database.Notification{
				Title:    "Produkte laufen in maximal einer Woche ab!",
				Message:  fmt.Sprintf("Das Produkt %s läuft ab", products[pi]),
				Priority: 8,
			}

			err = notificationRepository.SendNotification(users[ui], *notification)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func DeleteOldRecipes(recipeRepository *database.RecipeRepository, userRepository *database.UserRepository) error {
	users, err := userRepository.GetUsers()
	if err != nil {
		return err
	}
	for ui := range users {
		recipes, err := recipeRepository.GetRecipes(users[ui].Id)
		if err != nil {
			return err
		}

		for ri := range recipes {
			if !recipes[ri].IsFavorite && isOlderThanOneWeek(recipes[ri].CreatedAt) {
				err := recipeRepository.DeleteRecipe(recipes[ri].Id, users[ui].Id)
				if err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func isOlderThanOneWeek(t time.Time) bool {
	const week = 7 * 24 * time.Hour
	return time.Since(t) >= week
}

func ScheduleRecipeDeletion(recipeRepository *database.RecipeRepository, userRepository *database.UserRepository) error {
	loc, _ := time.LoadLocation(os.Getenv("TIMEZONE"))

	c := cron.New(cron.WithLocation(loc))

	_, err := c.AddFunc("0 1 * * *", func() {
		if err := DeleteOldRecipes(recipeRepository, userRepository); err != nil {
			log.Printf("Error while deleting old recipes: %v", err)
		}
	})
	if err != nil {
		return err
	}

	c.Start()

	return nil
}

func createUserHandler(userRepository *database.UserRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		var request struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = createUser(userRepository, request.Username, request.Password)
		if err != nil {
			log.Printf("CreateUser error: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)

		err = json.NewEncoder(w).Encode(map[string]string{"message": "User created successfully!"})
		if err != nil {
			return
		}
	}
}

func loginHandler(userRepository *database.UserRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		var request struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		id, err := userRepository.GetUserId(request.Username)
		if err != nil {
			log.Printf("Login error: %v", err)
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		user, err := userRepository.GetUser(id)
		if err != nil {
			log.Printf("Login error: %v", err)
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		match, err := argon2id.ComparePasswordAndHash(request.Password, user.PasswordHash)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		if !match {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = sessionManager.RenewToken(r.Context())
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		sessionManager.RememberMe(r.Context(), true)

		sessionManager.Put(r.Context(), "authenticated", true)
		sessionManager.Put(r.Context(), "username", user.Username)
		sessionManager.Put(r.Context(), "id", user.Id)

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]any{
			"message": "User logged successfully!",
			"user": map[string]any{
				"id":       user.Id,
				"username": user.Username,
				"diet":     user.Diet,
				"is_admin": user.IsAdmin,
			},
		})
		if err != nil {
			return
		}
	}
}

func meHandler(userRepository *database.UserRepository, sm *scs.SessionManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		ctx := r.Context()

		id, ok := sm.Get(ctx, "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		user, err := userRepository.GetUser(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		if err := sm.RenewToken(ctx); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		sm.SetDeadline(ctx, time.Now().Add(30*24*time.Hour))

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]any{
			"message": "authorized",
			"user": map[string]any{
				"id":       user.Id,
				"username": user.Username,
				"diet":     user.Diet,
				"is_admin": user.IsAdmin,
			},
		})
		if err != nil {
			return
		}
	}
}

func getProductsHandler(productRepository *database.ProductRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		products, err := productRepository.GetProducts(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(products)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
	}
}

func createProductHandler(productRepository *database.ProductRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Name   string    `json:"name"`
			Expire time.Time `json:"expire"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		product := database.Product{
			UserId: id,
			Name:   request.Name,
			Expire: request.Expire,
		}

		err = productRepository.CreateProduct(&product)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Product created successfully!"})
		if err != nil {
			return
		}
	}
}

func deleteProductHandler(productRepository *database.ProductRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Id int `json:"id"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		product, err := productRepository.GetProductById(request.Id, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		if product.UserId != id {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		err = productRepository.DeleteProduct(request.Id, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Product deleted successfully!"})
		if err != nil {
			return
		}
	}
}

func updateProductHandler(productRepository *database.ProductRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Id       int       `json:"id"`
			Name     string    `json:"name"`
			Expire   time.Time `json:"expire"`
			Position int       `json:"position"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		product := database.Product{
			Id:       request.Id,
			UserId:   id,
			Name:     request.Name,
			Expire:   request.Expire,
			Position: request.Position,
		}

		err = productRepository.UpdateProduct(&product, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
				return
			}
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Product updated successfully!"})
	}
}

func createApiKeyHandler(apiRepository *database.ApiRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		key, err := apiRepository.CreateKey(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"key": key})
	}
}

func getProductsWithKeyHandler(productRepository *database.ProductRepository, apiRepository *database.ApiRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		var request struct {
			Key string `json:"key"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		userId, err := apiRepository.GetUserId(request.Key)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		products, err := productRepository.GetProducts(userId)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(products)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
	}
}

func createProductByBarcodeHandler(productRepository *database.ProductRepository, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Barcode string    `json:"barcode"`
			Expire  time.Time `json:"expire"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		cacheKey := "barcode:" + request.Barcode

		productName, err := rdb.Get(r.Context(), cacheKey).Result()
		if errors.Is(err, redis.Nil) {
			productName, err = fetchProductNameFromBarcode(request.Barcode)
			if err != nil {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}

			if setErr := rdb.Set(r.Context(), cacheKey, productName, 30*24*time.Hour).Err(); setErr != nil {
				log.Printf("Error caching barcode %s: %v", request.Barcode, setErr)
			}
		} else if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		product := database.Product{
			UserId: id,
			Name:   productName,
			Expire: request.Expire,
		}

		err = productRepository.CreateProduct(&product)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(&product)
	}
}

func generateRecipeHandler(productRepository *database.ProductRepository, userRepository *database.UserRepository, recipeRepository *database.RecipeRepository, client llm.Client, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		products, err := productRepository.GetProducts(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		sort.Slice(products, func(i, j int) bool {
			return products[i].Name < products[j].Name
		})

		productBytes, err := json.Marshal(products)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		productHash := xxh3.Hash(productBytes)
		hashKey := strconv.FormatUint(productHash, 10)

		cached, err := rdb.Get(r.Context(), hashKey).Bytes()
		if err == nil {
			var recipe database.Recipe
			err = json.Unmarshal(cached, &recipe)
			if err != nil {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				log.Println(err)
				return
			}

			err = recipeRepository.CreateRecipe(recipe, id)
			if err != nil {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				log.Println(err)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			err = json.NewEncoder(w).Encode(&recipe)
			return
		} else if !errors.Is(err, redis.Nil) {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		user, err := userRepository.GetUser(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		diet := user.Diet

		prompt := BuildRecipePrompt(products, diet)

		response, err := client.Complete(r.Context(), prompt)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		var recipe database.Recipe

		err = json.Unmarshal([]byte(response), &recipe)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		if recipe.Name == "0" {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		err = recipeRepository.CreateRecipe(recipe, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		redisData, err := json.Marshal(recipe)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		err = rdb.Set(r.Context(), hashKey, redisData, 0).Err()
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			log.Println(err)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(recipe)
		if err != nil {
			return
		}
	}
}

func generateFreshRecipeHandler(productRepository *database.ProductRepository, userRepository *database.UserRepository, recipeRepository *database.RecipeRepository, client llm.Client, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		products, err := productRepository.GetProducts(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		sort.Slice(products, func(i, j int) bool {
			return products[i].Name < products[j].Name
		})

		productBytes, err := json.Marshal(products)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		productHash := xxh3.Hash(productBytes)
		hashKey := strconv.FormatUint(productHash, 10)

		user, err := userRepository.GetUser(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		diet := user.Diet

		prompt := BuildRecipePrompt(products, diet)

		response, err := client.Complete(r.Context(), prompt)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		var recipe database.Recipe

		err = json.Unmarshal([]byte(response), &recipe)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		if recipe.Name == "0" {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		err = recipeRepository.CreateRecipe(recipe, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		redisData, err := json.Marshal(recipe)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		err = rdb.Set(r.Context(), hashKey, redisData, 0).Err()
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(recipe)
		if err != nil {
			return
		}
	}
}

func updateDietHandler(userRepository *database.UserRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Diet string `json:"diet"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = userRepository.UpdateDiet(id, request.Diet)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully updated diet!"})
	}
}

func updatePasswordHandler(userRepository *database.UserRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Password    string `json:"password"`
			NewPassword string `json:"new_password"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		user, err := userRepository.GetUser(id)
		if err != nil {
			log.Printf("Login error: %v", err)
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		match, err := argon2id.ComparePasswordAndHash(request.Password, user.PasswordHash)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		if !match {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		hash, err := argon2id.CreateHash(request.NewPassword, argon2id.DefaultParams)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = userRepository.UpdatePasswordHash(id, hash)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully updated password!"})
	}
}

func getRecipesHandler(recipeRepository *database.RecipeRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		recipes, err := recipeRepository.GetRecipes(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(recipes)
	}
}

func deleteUserHandler(userRepository *database.UserRepository, recipeRepository *database.RecipeRepository, productRepository *database.ProductRepository, apiRepository *database.ApiRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		isAdmin, err := userRepository.IsAdmin(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		if !isAdmin {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Id int `json:"id"`
		}

		err = json.NewDecoder(r.Body).Decode(&request)

		err = DeleteUser(userRepository, recipeRepository, productRepository, apiRepository, request.Id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully deleted user!"})
	}
}

func deleteOwnUserHandler(userRepository *database.UserRepository, recipeRepository *database.RecipeRepository, productRepository *database.ProductRepository, apiRepository *database.ApiRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		err := DeleteUser(userRepository, recipeRepository, productRepository, apiRepository, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		err = sessionManager.Destroy(r.Context())
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully deleted user!"})
	}
}

func getUsersHandler(userRepository *database.UserRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		isAdmin, err := userRepository.IsAdmin(id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		if !isAdmin {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		users, err := userRepository.GetUsers()
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(users)
	}
}

func insertNotificationProviderHandler(notificationRepository *database.NotificationRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Provider string `json:"provider"`
			BaseUrl  string `json:"base_url"`
			Key      string `json:"key"`
			Topic    string `json:"topic"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		provider := database.NotificationProvider{
			UserId:   id,
			Provider: request.Provider,
			BaseUrl:  request.BaseUrl,
			Key:      request.Key,
			Topic:    request.Topic,
		}

		err = notificationRepository.InsertProvider(provider)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully inserted provider!"})
	}
}

func sendTestNotificationHandler(notificationRepository *database.NotificationRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority int    `json:"priority"`
		}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		notification := database.Notification{
			Title:    request.Title,
			Message:  request.Message,
			Priority: request.Priority,
		}

		err = notificationRepository.SendNotification(id, notification)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully sent test notification!"})
	}
}

func logOutHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		}

		err := sessionManager.Destroy(r.Context())
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully logged out!"})
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
	}
}

func toggleFavoriteHandler(recipeRepository *database.RecipeRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Id int `json:"id"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = recipeRepository.ToggleFavorite(request.Id, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Toggle successfully!"})
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
	}
}

func deleteRecipeHandler(recipeRepository *database.RecipeRepository) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		id, ok := sessionManager.Get(r.Context(), "id").(int)
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		var request struct {
			Id int `json:"id"`
		}

		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}

		err = recipeRepository.DeleteRecipe(request.Id, id)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]string{"message": "Successfully deleted recipe!"})
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
	}
}

type spaFileSystem struct {
	base http.FileSystem
}

func (fs spaFileSystem) Open(name string) (http.File, error) {
	file, err := fs.base.Open(name)
	if err == nil {
		return file, nil
	}

	return fs.base.Open("index.html")
}

func runServer() {
	println("Starting Smartfridge App")

	err := godotenv.Load(".env")
	if err != nil {
		log.Println("no .env; using system environment variables")
	}

	isHTTPS, err := strconv.ParseBool(os.Getenv("HTTPS"))
	if err != nil {
		log.Fatal("Error parsing environment variable HTTPS")
	}

	frontendFS, err := fs.Sub(smartfridgeApp, "frontend/dist")
	if err != nil {
		log.Fatal("Error loading frontend filesystem")
	}

	dbConnection, err := sql.Open("postgres", os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal("Error connecting to database")
	}

	err = runMigrations(dbConnection)
	if err != nil {
		log.Fatal(err)
	}

	sessionManager = scs.New()
	sessionManager.Store = postgresstore.New(dbConnection)
	sessionManager.Lifetime = 720 * time.Hour
	sessionManager.Cookie.HttpOnly = true
	sessionManager.Cookie.Secure = isHTTPS
	sessionManager.Cookie.SameSite = http.SameSiteLaxMode

	sessionRepository := database.SessionRepository{Db: dbConnection}

	err = sessionRepository.CreateTable()
	if err != nil {
		return
	}

	dbConnection.SetMaxOpenConns(25)
	dbConnection.SetMaxIdleConns(10)
	dbConnection.SetConnMaxLifetime(5 * time.Minute)
	defer dbConnection.Close()

	userRepository := &database.UserRepository{Db: dbConnection}
	err = userRepository.CreateTable()
	if err != nil {
		log.Fatal(err)
	}

	productRepository := &database.ProductRepository{Db: dbConnection}
	err = productRepository.CreateTable()
	if err != nil {
		log.Fatal(err)
	}

	recipeRepository := &database.RecipeRepository{Db: dbConnection}
	err = recipeRepository.CreateTable()
	if err != nil {
		log.Fatal(err)
	}

	apiRepository := &database.ApiRepository{Db: dbConnection}
	err = apiRepository.CreateTable()
	if err != nil {
		log.Fatal(err)
	}

	notificationRepository := &database.NotificationRepository{Db: dbConnection}
	err = notificationRepository.CreateTable()
	if err != nil {
		log.Fatal(err)
	}

	client, err := llm.NewFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:     os.Getenv("REDIS_URL"),
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       0,
	})

	pong, err := rdb.Ping(ctx).Result()
	if err != nil {
		log.Fatal(err)
	}
	log.Println(pong)

	err = initNotificationCronjob(productRepository, notificationRepository)
	if err != nil {
		log.Fatal(err)
	}

	err = ScheduleRecipeDeletion(recipeRepository, userRepository)
	if err != nil {
		log.Fatal(err)
	}

	bringSvc := &BringService{
		Repo:      recipeRepository,
		SecretKey: []byte(os.Getenv("BRING_SECRET")),
		BaseURL:   os.Getenv("BASE_URL"),
	}

	mux := http.NewServeMux()

	strictLimiter := ratelimiter.NewIPRateLimiter(rate.Every(time.Minute/5), 2)

	mux.Handle("/api/create_user", strictLimiter.Middleware(createUserHandler(userRepository)))
	mux.Handle("/api/login", strictLimiter.Middleware(loginHandler(userRepository)))
	mux.Handle("/api/me", meHandler(userRepository, sessionManager))
	mux.Handle("/api/get_products", getProductsHandler(productRepository))
	mux.Handle("/api/create_product", createProductHandler(productRepository))
	mux.Handle("/api/delete_product", deleteProductHandler(productRepository))
	mux.Handle("/api/update_product", updateProductHandler(productRepository))
	mux.Handle("/api/create_product_barcode", createProductByBarcodeHandler(productRepository, rdb))
	mux.Handle("/api/create_key", createApiKeyHandler(apiRepository))
	mux.Handle("/api/get_products_with_key", getProductsWithKeyHandler(productRepository, apiRepository))
	mux.Handle("/api/generate_recipe", strictLimiter.Middleware(generateRecipeHandler(productRepository, userRepository, recipeRepository, client, rdb)))
	mux.Handle("/api/generate_fresh_recipe", strictLimiter.Middleware(generateFreshRecipeHandler(productRepository, userRepository, recipeRepository, client, rdb)))
	mux.Handle("/api/update_diet", updateDietHandler(userRepository))
	mux.Handle("/api/update_password", updatePasswordHandler(userRepository))
	mux.Handle("/api/get_recipes", getRecipesHandler(recipeRepository))
	mux.Handle("/api/delete_user", deleteUserHandler(userRepository, recipeRepository, productRepository, apiRepository))
	mux.Handle("/api/get_users", getUsersHandler(userRepository))
	mux.Handle("/api/insert_notification_provider", insertNotificationProviderHandler(notificationRepository))
	mux.Handle("/api/send_test_notification", strictLimiter.Middleware(sendTestNotificationHandler(notificationRepository)))
	mux.Handle("/api/logout", logOutHandler())
	mux.Handle("/api/toggle_favorite", toggleFavoriteHandler(recipeRepository))
	mux.Handle("/api/delete_recipe", deleteRecipeHandler(recipeRepository))
	mux.Handle("/api/delete_own_user", deleteOwnUserHandler(userRepository, recipeRepository, productRepository, apiRepository))
	mux.HandleFunc("/public/bring/recipe", bringSvc.PublicRecipeHTMLHandler)
	mux.HandleFunc("/api/recipes/{id}/bring-url", bringSvc.GetBringShareURLHandler)

	mux.Handle("/", http.FileServer(spaFileSystem{http.FS(frontendFS)}))

	port := os.Getenv("PORT")

	if port == "" {
		port = defaultPort
	}

	ip := GetOutboundIP()

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      sessionManager.LoadAndSave(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	log.Printf("SmartFridge running on http://localhost:%s and http://%s:%s", port, ip, port)
	log.Fatal(srv.ListenAndServe())
}

func init() {
	rootCmd.AddCommand(toggleAdminCmd)
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}
