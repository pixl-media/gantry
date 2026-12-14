import { useQueryClient } from '@tanstack/react-query';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { expect, it } from 'vitest';
import { Route, Routes } from 'react-router';
import { json, mockFetch, renderWithProviders } from '../test/render';
import { StacksPage } from '../pages/StacksPage';
import { RequireAuth } from './RequireAuth';

/** What the web UI's proxy answers while the agent is down. */
const badGateway = () =>
  new Response(null, { status: 502, headers: { 'Content-Length': '0' } });

const unreachable = /agent can't be reached/;

function Reload() {
  const queryClient = useQueryClient();
  return (
    <button onClick={() => void queryClient.invalidateQueries()}>Reload</button>
  );
}

function renderApp(page = <StacksPage />) {
  renderWithProviders(
    <>
      <Reload />
      <Routes>
        <Route path="/login" element={<div>Login page</div>} />
        <Route path="/" element={<RequireAuth>{page}</RequireAuth>} />
      </Routes>
    </>,
  );
}

/** An agent that can go down; `down` names the paths that answer 502. */
function fakeAgent(down: string[]) {
  return mockFetch((req) => {
    const path = new URL(req.url).pathname;
    if (down.includes(path)) return badGateway();
    if (path === '/api/v1/session') {
      return json({ method: 'cookie', expiresAt: '2026-11-13T00:00:00Z' });
    }
    return json({ stacks: [], dockerAvailable: true, warnings: [] });
  });
}

it('says that the agent is down, instead of crashing or logging out', async () => {
  const down = ['/api/v1/session', '/api/v1/stacks'];
  fakeAgent(down);
  renderApp(<div>Page</div>);
  expect(await screen.findByText(unreachable)).toBeInTheDocument();
  expect(screen.queryByText('Login page')).not.toBeInTheDocument();

  // Carries on by itself.
  down.length = 0;
  expect(
    await screen.findByText('Page', {}, { timeout: 8000 }),
  ).toBeInTheDocument();
}, 10_000);

it('shows an error when only the stacks get an empty 502', async () => {
  fakeAgent(['/api/v1/stacks']);
  renderApp();
  expect(await screen.findByText(unreachable)).toBeInTheDocument();
});

it('keeps an open page when the agent goes down', async () => {
  const down: string[] = [];
  const fetch = fakeAgent(down);
  renderApp(<input aria-label="draft" />);
  await userEvent.type(await screen.findByLabelText('draft'), 'unsaved');
  down.push('/api/v1/session');
  const before = fetch.requests.length;
  await userEvent.click(screen.getByRole('button', { name: 'Reload' }));
  await waitFor(() => expect(fetch.requests.length).toBeGreaterThan(before));
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(screen.getByLabelText('draft')).toHaveValue('unsaved');
});

it('goes to the login page without a session', async () => {
  mockFetch(() => json({ error: 'unauthorized', code: 'unauthorized' }, 401));
  renderApp();
  expect(await screen.findByText('Login page')).toBeInTheDocument();
});
