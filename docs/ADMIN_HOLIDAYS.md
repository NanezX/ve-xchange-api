# Admin API: Gestión de Feriados

Endpoint para agregar/eliminar feriados bancarios sin redeploy. Útil para fechas variables (Carnaval, Semana Santa) que cambian cada año.

## Endpoints

### `GET /admin/holidays`

Devuelve la lista de todos los feriados activos (12 fijos + agregados dinámicamente).

```json
["01-01", "05-01", "06-24", "07-05", "07-24", "10-12", "12-25"]
```

### `POST /admin/holidays`

Agrega un feriado.

```json
{ "date": "04-01" }
```

| Código | Significado |
|---|---|
| `201` | Creado |
| `400` | Formato inválido (no es `MM-DD` o fecha inválida) |
| `409` | Ya existe |

### `DELETE /admin/holidays/{mm_dd}`

Elimina un feriado.

```json
{}
```

| Código | Significado |
|---|---|
| `200` | Eliminado |
| `404` | No existe |

### `DELETE /admin/holidays` (opcional, batch)

Elimina todos los feriados agregados dinámicamente, dejando solo los fijos.

## Persistencia

Solo en memoria. No hay tabla en PostgreSQL. Los feriados agregados se pierden al reiniciar el servidor.

| Operación | Se pierde al reiniciar |
|---|---|
| `staticHolidays` (fijos en código) | No |
| Agregados vía API | Sí |

## Plan de implementación

### Archivos a crear

| Archivo | Contenido |
|---|---|
| `internal/handler/handler_admin.go` | Handlers de los 3 endpoints. |
| `internal/handler/handler_admin_test.go` | Tests: agregar, eliminar, duplicado, inexistente, formato inválido. |

### Archivos a modificar

| Archivo | Cambio |
|---|---|
| `internal/provider/bcv.go` | Mutex + `AddHoliday`/`RemoveHoliday`/`ListHolidays` exportadas. `isBankingHoliday` usa `RLock`. |
| `internal/handler/handlers.go` | Nada — nuevo archivo separado. |
| `cmd/server/main.go` | Registrar rutas `GET /admin/holidays`, `POST /admin/holidays`, `DELETE /admin/holidays/{mm_dd}`. |
| `docs/BCV_CHANGELOG.md` | Documentar API admin. |
| `api/openapi.yaml` | Agregar paths y schemas de admin holidays. |

### Thread safety

```go
var (
    holidaysMu sync.RWMutex
    holidays   = map[string]struct{}{
        "01-01": {}, "05-01": {}, "06-24": {}, "07-05": {},
        "07-24": {}, "10-12": {}, "12-25": {},
    }
)

func AddHoliday(mmdd string) error {
    t, err := time.Parse("01-02", mmdd)
    if err != nil {
        return fmt.Errorf("invalid date format %q, expected MM-DD", mmdd)
    }
    mmdd = t.Format("01-02")
    holidaysMu.Lock()
    defer holidaysMu.Unlock()
    if _, ok := holidays[mmdd]; ok {
        return fmt.Errorf("holiday %q already exists", mmdd)
    }
    holidays[mmdd] = struct{}{}
    return nil
}

func RemoveHoliday(mmdd string) error {
    t, err := time.Parse("01-02", mmdd)
    if err != nil {
        return fmt.Errorf("invalid date format %q, expected MM-DD", mmdd)
    }
    mmdd = t.Format("01-02")
    holidaysMu.Lock()
    defer holidaysMu.Unlock()
    if _, ok := holidays[mmdd]; !ok {
        return fmt.Errorf("holiday %q not found", mmdd)
    }
    delete(holidays, mmdd)
    return nil
}

func ListHolidays() []string {
    holidaysMu.RLock()
    defer holidaysMu.RUnlock()
    result := make([]string, 0, len(holidays))
    for k := range holidays {
        result = append(result, k)
    }
    sort.Strings(result)
    return result
}

func isBankingHoliday(d time.Time) bool {
    holidaysMu.RLock()
    defer holidaysMu.RUnlock()
    _, ok := holidays[d.Format("01-02")]
    return ok
}
```

### Cobertura de tests

- Agregar feriado válido → `201`
- Agregar mismo feriado dos veces → `409`
- Agregar formato inválido (`"abc"`, `"13-32"`, `"01-0"`) → `400`
- Eliminar feriado existente → `200`
- Eliminar feriado inexistente → `404`
- `ListHolidays` incluye los fijos y los agregados
- Race condition: acceso concurrente entre `isBankingHoliday` y `AddHoliday`

### Seguridad

Sin auth. El endpoint asume que corre en una red interna o que un proxy revierte `/admin` si se expone públicamente. Futura mejora: API key simple.

## Ejemplo de uso

```bash
# Agregar Jueves Santo 2027
curl -X POST http://localhost:8080/admin/holidays \
  -H 'Content-Type: application/json' \
  -d '{"date": "04-01"}'

# Agregar Viernes Santo 2027
curl -X POST http://localhost:8080/admin/holidays \
  -H 'Content-Type: application/json' \
  -d '{"date": "04-02"}'

# Agregar Carnaval 2027 (lunes y martes)
curl -X POST http://localhost:8080/admin/holidays \
  -H 'Content-Type: application/json' \
  -d '{"date": "02-08"}'
curl -X POST http://localhost:8080/admin/holidays \
  -H 'Content-Type: application/json' \
  -d '{"date": "02-09"}'

# Ver feriados activos
curl http://localhost:8080/admin/holidays

# Eliminar uno
curl -X DELETE http://localhost:8080/admin/holidays/02-09
```
