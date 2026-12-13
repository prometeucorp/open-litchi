import { useCallback, useEffect, useState } from 'react';
import {
  APIError,
  consumeHashToken,
  getAuthToken,
  syncAuthCookie,
} from './shared/api/client';
import { HubProvider } from './hub/HubProvider';
import { AppWorkspace } from './app/AppWorkspace';
import { CapabilityProvider } from './app/CapabilityContext';

// Consume #token=... from the URL hash synchronously before any API request fires
consumeHashToken();

export function App() {
  const [authModalOpen, setAuthModalOpen] = useState(false);
  const [authRequired, setAuthRequired] = useState(false);
  const [authRevision, setAuthRevision] = useState(0);
  const [hasAuthToken, setHasAuthToken] = useState(() => {
    consumeHashToken();
    return Boolean(getAuthToken());
  });
  const [bannerError, setBannerError] = useState<string | null>(null);

  useEffect(() => {
    syncAuthCookie();
  }, []);

  const handleAuthRequired = useCallback(() => {
    setAuthRequired(true);
    setAuthModalOpen(true);
  }, []);

  const handleApiError = useCallback(
    (err: unknown, silent = false) => {
      if (err instanceof APIError && err.status === 401) {
        handleAuthRequired();
        return;
      }
      if (!silent) {
        setBannerError(err instanceof Error ? err.message : 'Unable to reach server.');
      }
    },
    [handleAuthRequired],
  );

  const handleAuthSaved = useCallback(() => {
    setHasAuthToken(Boolean(getAuthToken()));
    setAuthModalOpen(false);
    setAuthRequired(false);
    setBannerError(null);
    setAuthRevision((v) => v + 1);
  }, []);

  useEffect(() => {
    const onHashChange = () => {
      if (consumeHashToken()) {
        handleAuthSaved();
      }
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, [handleAuthSaved]);

  return (
    <CapabilityProvider authRevision={authRevision} onAuthRequired={handleAuthRequired}>
      <HubProvider
        authRequired={authRequired}
        authRevision={authRevision}
        onApiError={handleApiError}
      >
        <AppWorkspace
          authRequired={authRequired}
          authModalOpen={authModalOpen}
          hasAuthToken={hasAuthToken}
          bannerError={bannerError}
          onOpenAuth={() => setAuthModalOpen(true)}
          onCloseAuth={() => setAuthModalOpen(false)}
          onAuthSaved={handleAuthSaved}
          onClearError={() => setBannerError(null)}
          onApiError={handleApiError}
        />
      </HubProvider>
    </CapabilityProvider>
  );
}

export default App;
