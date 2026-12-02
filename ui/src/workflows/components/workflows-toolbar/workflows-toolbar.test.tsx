import {fireEvent, render, waitFor} from '@testing-library/react';
import {NotificationType} from 'argo-ui/src/components/notifications/notifications';
import {createMemoryHistory} from 'history';
import React from 'react';

import {Context} from '../../../shared/context';
import {archivalStatus, Workflow} from '../../../shared/models';
import requests from '../../../shared/services/requests';
import {OperationDisabled} from '../../../shared/workflow-operations-map';
import {WorkflowsToolbar} from './workflows-toolbar';

describe('bulk workflow delete', () => {
    const liveURL = 'api/v1/workflows/argo/example?deleteOptions.preconditions.uid=selected-uid';
    const archiveURL = 'api/v1/archived-workflows/selected-uid?namespace=argo';

    afterEach(() => jest.restoreAllMocks());

    function renderToolbar(deleteArchive: boolean) {
        const workflow: Workflow = {
            metadata: {name: 'example', namespace: 'argo', uid: 'selected-uid', labels: {[archivalStatus]: 'Persisted'}},
            spec: {entrypoint: 'example', templates: [{name: 'example'}]}
        };
        const confirm = jest.fn().mockResolvedValueOnce(true).mockResolvedValueOnce(deleteArchive);
        const show = jest.fn();
        const loadWorkflows = jest.fn();
        const {getByRole} = render(
            <Context.Provider value={{popup: {confirm, prompt: jest.fn()}, notifications: {show}, navigation: null, history: createMemoryHistory()}}>
                <WorkflowsToolbar
                    selectedWorkflows={new Map([[workflow.metadata.uid, workflow]])}
                    disabledActions={{} as OperationDisabled}
                    clearSelection={jest.fn()}
                    loadWorkflows={loadWorkflows}
                />
            </Context.Provider>
        );
        fireEvent.click(getByRole('button', {name: 'DELETE'}));
        return {show, loadWorkflows};
    }

    it('deletes the live copy of a persisted workflow even when keeping its archive record', async () => {
        const request = jest.spyOn(requests, 'delete').mockImplementation(() => Promise.resolve({body: {}}) as any);
        const {loadWorkflows} = renderToolbar(false);
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));
        expect(request.mock.calls).toEqual([[liveURL]]);
    });

    it('deletes both copies when the archive prompt is confirmed', async () => {
        const request = jest.spyOn(requests, 'delete').mockImplementation(() => Promise.resolve({body: {}}) as any);
        const {loadWorkflows} = renderToolbar(true);
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));
        expect(request.mock.calls).toEqual([[liveURL], [archiveURL]]);
    });

    it('allows deleting the archive of a workflow that no longer exists in the cluster', async () => {
        const request = jest
            .spyOn(requests, 'delete')
            .mockImplementationOnce(() => Promise.reject({status: 404}) as any)
            .mockImplementationOnce(() => Promise.resolve({body: {}}) as any);
        const {loadWorkflows, show} = renderToolbar(true);
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));
        expect(request.mock.calls).toEqual([[liveURL], [archiveURL]]);
        expect(show).toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Success}));
    });

    it('reports a live deletion failure and leaves the archive untouched', async () => {
        const request = jest.spyOn(requests, 'delete').mockImplementation(() => Promise.reject({status: 403}) as any);
        const {loadWorkflows, show} = renderToolbar(true);
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));
        expect(request.mock.calls).toEqual([[liveURL]]);
        expect(show).toHaveBeenCalledTimes(1);
        expect(show).toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Error}));
    });
});
