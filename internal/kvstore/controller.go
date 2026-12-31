package kvstore

import (
	"errors"
	"fmt"
	"sync"

	log "github.com/sirupsen/logrus"
)

var (
	controllerMu      sync.RWMutex
	homeProvider      func() (KVClient, bool, error)
	localEnabled      bool
	localStore        *BoltStore
	localPath         string
	localConfig       boltStoreConfig
	localOpts         []BoltStoreOption
	localErr          error
	openBoltStoreFunc = OpenBoltStore
)

// RegisterHomeProvider installs the Home KV lookup and returns the previous one.
func RegisterHomeProvider(fn func() (KVClient, bool, error)) func() (KVClient, bool, error) {
	controllerMu.Lock()
	previous := homeProvider
	homeProvider = fn
	controllerMu.Unlock()
	return previous
}

// ConfigureLocal enables, reconfigures, or disables the local bbolt-backed KV store.
func ConfigureLocal(enabled bool, rawPath string, opts ...BoltStoreOption) error {
	controllerMu.Lock()
	defer controllerMu.Unlock()

	if !enabled {
		return shutdownLocalLocked()
	}

	desiredConfig := resolveBoltStoreConfig(opts...)

	resolvedPath, errResolve := ResolvePath(rawPath)
	if errResolve != nil {
		if localStore != nil {
			if errClose := localStore.Close(); errClose != nil {
				log.Errorf("local kv store close failed: %v", errClose)
			}
			localStore = nil
			localPath = ""
			localConfig = boltStoreConfig{}
			localOpts = nil
		}
		localEnabled = true
		localErr = errResolve
		log.Errorf("local kv store resolve path failed: %v", errResolve)
		return errResolve
	}

	if localStore != nil && localPath == resolvedPath && localConfig == desiredConfig && localErr == nil {
		localEnabled = true
		return nil
	}

	samePathReconfigure := localStore != nil && localPath == resolvedPath && localErr == nil
	prevConfig := localConfig
	prevOpts := localOpts

	if localStore != nil {
		if errClose := localStore.Close(); errClose != nil {
			log.Errorf("local kv store close failed: %v", errClose)
		}
		localStore = nil
		localPath = ""
		localConfig = boltStoreConfig{}
		localOpts = nil
	}

	store, errOpen := openBoltStoreFunc(resolvedPath, opts...)
	if errOpen != nil {
		if samePathReconfigure {
			restored, errRestore := openBoltStoreFunc(resolvedPath, prevOpts...)
			if errRestore == nil {
				localEnabled = true
				localStore = restored
				localPath = resolvedPath
				localConfig = prevConfig
				localOpts = prevOpts
				localErr = nil
				log.Errorf("local kv store reconfigure failed (path=%s), restored previous options: %v", resolvedPath, errOpen)
				return fmt.Errorf("local kv store reconfigure failed (restored previous options): %w", errOpen)
			}
			localEnabled = true
			localErr = errors.Join(errOpen, errRestore)
			log.Errorf("local kv store reconfigure failed (path=%s) and rollback failed: %v", resolvedPath, localErr)
			return localErr
		}
		localEnabled = true
		localErr = errOpen
		log.Errorf("local kv store open failed (path=%s): %v", resolvedPath, errOpen)
		return errOpen
	}

	localEnabled = true
	localStore = store
	localPath = resolvedPath
	localConfig = desiredConfig
	localOpts = append([]BoltStoreOption(nil), opts...)
	localErr = nil
	return nil
}

// ShutdownLocal closes any open local BoltStore and resets local KV state to disabled.
func ShutdownLocal() error {
	controllerMu.Lock()
	defer controllerMu.Unlock()
	return shutdownLocalLocked()
}

func shutdownLocalLocked() error {
	var errClose error
	if localStore != nil {
		errClose = localStore.Close()
	}
	localEnabled = false
	localStore = nil
	localPath = ""
	localConfig = boltStoreConfig{}
	localOpts = nil
	localErr = nil
	return errClose
}

// CurrentKVClient returns the active KVClient using the three-tier routing order:
//  1. Home KV when Home mode is active (never falling back to local bbolt).
//  2. Local BoltStore when server.kv-store.disabled is false.
//  3. (nil, false, nil) for default in-memory storage.
func CurrentKVClient() (KVClient, bool, error) {
	if client, homeMode, errHome := CurrentHomeKVClient(); homeMode {
		return client, true, errHome
	}

	controllerMu.RLock()
	defer controllerMu.RUnlock()

	if !localEnabled {
		return nil, false, nil
	}
	if localErr != nil {
		return nil, true, fmt.Errorf("local kv store unavailable: %w", localErr)
	}
	if localStore == nil {
		return nil, true, fmt.Errorf("local kv store unavailable: %w", errStoreClosed)
	}
	return localStore, true, nil
}

// CurrentHomeKVClient returns the Home backend without using a process-local store.
func CurrentHomeKVClient() (KVClient, bool, error) {
	controllerMu.RLock()
	provider := homeProvider
	controllerMu.RUnlock()

	if provider != nil {
		return provider()
	}
	return nil, false, nil
}
