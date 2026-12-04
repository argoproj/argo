import {fireEvent, render, waitFor} from '@testing-library/react';
import React from 'react';

import {ContextApis, Provider} from '../../../shared/context';
import {archivalStatus, Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import {WorkflowsToolbar} from './workflows-toolbar';

function workflowWithArchivalStatus(status?: string): Workflow {
    return {
        metadata: {name: 'my-wf', namespace: 'argo', uid: 'my-uid', labels: status ? {[archivalStatus]: status} : {}},
        spec: {}
    } as Workflow;
}

function renderToolbar(wf: Workflow, deleteArchived: boolean) {
    const apis = {
        popup: {confirm: jest.fn().mockResolvedValueOnce(true).mockResolvedValueOnce(deleteArchived)},
        notifications: {show: jest.fn()}
    } as unknown as ContextApis;
    const loadWorkflows = jest.fn();
    const {container} = render(
        <Provider value={apis}>
            <WorkflowsToolbar selectedWorkflows={new Map([[wf.metadata.uid, wf]])} disabledActions={{} as any} clearSelection={jest.fn()} loadWorkflows={loadWorkflows} />
        </Provider>
    );
    fireEvent.click(container.querySelector('.workflows-toolbar__actions--DELETE'));
    return {loadWorkflows};
}

describe('WorkflowsToolbar delete', () => {
    beforeEach(() => {
        jest.restoreAllMocks();
        jest.spyOn(services.workflows, 'delete').mockResolvedValue({} as any);
        jest.spyOn(services.workflows, 'deleteArchived').mockResolvedValue({} as any);
    });

    it('deletes a persisted workflow from the cluster when the cluster still has it', async () => {
        const get = jest.spyOn(services.workflows, 'get').mockResolvedValue(workflowWithArchivalStatus('Archived'));

        const {loadWorkflows} = renderToolbar(workflowWithArchivalStatus('Persisted'), true);

        await waitFor(() => expect(loadWorkflows).toHaveBeenCalled());
        expect(get).toHaveBeenCalledWith('argo', 'my-wf', 'my-uid');
        expect(services.workflows.delete).toHaveBeenCalledWith('my-wf', 'argo');
        expect(services.workflows.deleteArchived).toHaveBeenCalledWith('my-uid', 'argo');
    });

    it('only deletes a persisted workflow from the database when the cluster no longer has it', async () => {
        jest.spyOn(services.workflows, 'get').mockResolvedValue(workflowWithArchivalStatus('Persisted'));

        const {loadWorkflows} = renderToolbar(workflowWithArchivalStatus('Persisted'), true);

        await waitFor(() => expect(loadWorkflows).toHaveBeenCalled());
        expect(services.workflows.delete).not.toHaveBeenCalled();
        expect(services.workflows.deleteArchived).toHaveBeenCalledWith('my-uid', 'argo');
    });

    it('deletes a live workflow from the cluster without looking it up', async () => {
        const get = jest.spyOn(services.workflows, 'get');

        const {loadWorkflows} = renderToolbar(workflowWithArchivalStatus(), false);

        await waitFor(() => expect(loadWorkflows).toHaveBeenCalled());
        expect(get).not.toHaveBeenCalled();
        expect(services.workflows.delete).toHaveBeenCalledWith('my-wf', 'argo');
        expect(services.workflows.deleteArchived).not.toHaveBeenCalled();
    });
});
