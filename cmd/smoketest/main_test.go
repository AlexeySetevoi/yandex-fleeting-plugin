package main

import (
	"strings"
	"testing"

	"github.com/AlexeySetevoi/yandex-fleeting-plugin/internal/yandexapi"
)

func TestRefuseExisting(t *testing.T) {
	instances := []yandexapi.Instance{
		{ID: "foreign", Labels: map[string]string{"fleeting-group": "ci-linux"}},
		{ID: "unlabeled", Name: "smoketest-1234abcd"},
	}
	if err := refuseExisting(instances, "smoketest"); err != nil {
		t.Errorf("instances of other groups must not block the run: %v", err)
	}

	// остановленная ВМ группы тоже считается
	instances = append(instances, yandexapi.Instance{
		ID:     "kept",
		Status: yandexapi.StatusStopped,
		Labels: map[string]string{"fleeting-group": "smoketest"},
	})
	err := refuseExisting(instances, "smoketest")
	if err == nil || !strings.Contains(err.Error(), "kept") || strings.Contains(err.Error(), "foreign") {
		t.Errorf("got %v, want an error naming only the kept instance", err)
	}
}
