import { Alert, Box, CircularProgress } from '@mui/material';
import { useQueryClient } from '@tanstack/react-query';
import { useEffect, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Navigate, useLocation } from 'react-router';
import { isAgentUnreachable, setUnauthorizedHandler } from '../api/client';
import { useSession } from '../api/queries';
import { errorMessage } from '../lib/errors';

/** Shows children only when logged in; otherwise redirects to /login. */
export function RequireAuth({ children }: { children: ReactNode }) {
  const { t } = useTranslation();
  const session = useSession();
  const location = useLocation();
  const queryClient = useQueryClient();

  // Any 401 (e.g. an expired session) re-checks the session, which then
  // redirects to the login page.
  useEffect(() => {
    setUnauthorizedHandler(() =>
      queryClient.invalidateQueries({ queryKey: ['get', '/api/v1/session'] }),
    );
  }, [queryClient]);

  if (session.isPending) {
    return (
      <Box sx={{ display: 'grid', placeItems: 'center', minHeight: '50vh' }}>
        <CircularProgress />
      </Box>
    );
  }
  if (isAgentUnreachable(session.error)) {
    // Says nothing about the session: keep an open page, and what is being
    // edited there.
    if (session.data) return children;
    return (
      <Box sx={{ p: 2 }}>
        <Alert severity="error">{errorMessage(t, session.error)}</Alert>
      </Box>
    );
  }
  if (session.isError) {
    return <Navigate to="/login" replace state={{ from: location.pathname }} />;
  }
  return children;
}
