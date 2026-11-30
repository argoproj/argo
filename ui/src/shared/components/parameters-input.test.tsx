import {fireEvent, render, screen} from '@testing-library/react';
import React from 'react';

import {Parameter} from '../models';
import {getParameterValidationError, hasInvalidParameters, ParametersInput} from './parameters-input';

describe('getParameterValidationError', () => {
    it('returns undefined when the parameter has no pattern', () => {
        expect(getParameterValidationError({name: 'p', value: 'anything'})).toBeUndefined();
    });

    it('returns undefined when the value matches the pattern', () => {
        expect(getParameterValidationError({name: 'p', value: 'v1.2.3', pattern: '^v[0-9]+\\.[0-9]+\\.[0-9]+$'})).toBeUndefined();
    });

    it('returns an error when the value does not match the pattern', () => {
        expect(getParameterValidationError({name: 'p', value: '1.2.3', pattern: '^v[0-9]+'})).toBe('Value must match the pattern ^v[0-9]+');
    });

    it('matches unanchored, like the server', () => {
        expect(getParameterValidationError({name: 'p', value: 'xx-abc-yy', pattern: 'abc'})).toBeUndefined();
    });

    it('falls back to the default value', () => {
        expect(getParameterValidationError({name: 'p', default: 'bad', pattern: '^good$'})).toBeDefined();
    });

    it('checks an empty value', () => {
        expect(getParameterValidationError({name: 'p', value: '', pattern: '^.+$'})).toBeDefined();
    });

    it('does not check a parameter without a value', () => {
        expect(getParameterValidationError({name: 'p', pattern: '^.+$'})).toBeUndefined();
    });

    it('leaves patterns the browser cannot compile to the server', () => {
        // (?i) is valid RE2 but not valid JavaScript
        expect(getParameterValidationError({name: 'p', value: 'ABC', pattern: '(?i)^abc$'})).toBeUndefined();
    });
});

describe('hasInvalidParameters', () => {
    it('is true only if some parameter is invalid', () => {
        const valid: Parameter = {name: 'a', value: 'ok', pattern: '^ok$'};
        const invalid: Parameter = {name: 'b', value: 'ng', pattern: '^ok$'};
        expect(hasInvalidParameters([])).toBe(false);
        expect(hasInvalidParameters([valid])).toBe(false);
        expect(hasInvalidParameters([valid, invalid])).toBe(true);
    });
});

describe('ParametersInput', () => {
    function Harness({initial}: {initial: Parameter[]}) {
        const [parameters, setParameters] = React.useState(initial);
        return <ParametersInput parameters={parameters} onChange={setParameters} />;
    }

    it('shows an error while the value does not match the pattern', () => {
        render(<Harness initial={[{name: 'version', value: 'v1', pattern: '^v[0-9]+$'}]} />);
        const input = screen.getByLabelText('version');
        expect(screen.queryByRole('alert')).toBeNull();
        expect(input.getAttribute('aria-invalid')).toBe('false');

        fireEvent.change(input, {target: {value: 'latest'}});
        expect(screen.getByRole('alert').textContent).toContain('Value must match the pattern ^v[0-9]+$');
        expect(input.getAttribute('aria-invalid')).toBe('true');

        fireEvent.change(input, {target: {value: 'v2'}});
        expect(screen.queryByRole('alert')).toBeNull();
    });

    it('shows the pattern as a placeholder', () => {
        render(<Harness initial={[{name: 'version', value: '', pattern: '^v[0-9]+$'}]} />);
        expect(screen.getByLabelText('version').getAttribute('placeholder')).toBe('^v[0-9]+$');
    });
});
